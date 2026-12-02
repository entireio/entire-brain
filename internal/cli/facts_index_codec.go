package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	factIndexSchemaVersion          = 2
	factIndexTokenizerVersion       = 1 // Bump when document tokenization changes.
	factIndexMaxBytes         int64 = 8 << 20
	factIndexMaxDocuments           = 100000
	factIndexMaxTerms               = 100000
	factIndexMaxRecordBytes         = 1 << 20
	factIndexMaxSourceBytes   int64 = 64 << 20
	factIndexMagic                  = "BRNLEX2\n"
	factIndexDataKind               = byte(0)
	factIndexBudgetKind             = byte(1)
)

var (
	errFactIndexUnsafe     = errors.New("unsafe fact index cache")
	errFactIndexBudget     = errors.New("fact index cache budget exceeded")
	errFactIndexCorrupt    = errors.New("corrupt fact index cache")
	errFactIndexOverBudget = errors.New("fact index preparation does not fit the cache budget")
)

type factIndexSignature = [sha256.Size]byte

type factIndexPosting struct {
	Document  int
	Frequency int
}

// Only lexical preparation is cached. IDs, status, recency, related families,
// effective loci and result payloads always come from the current canonical read.
type factPreparedIndex struct {
	signatures []factIndexSignature
	lengths    []int
	terms      []string
	spans      [][2]uint32
	data       []byte
	generation string
	reused     bool
}

func factIndexLexicalSignature(record factRecord) (factIndexSignature, int64, error) {
	size := int64(len(record.Text)) + 1
	for i, path := range record.Paths {
		size += int64(len(path))
		if i > 0 {
			size++
		}
		if size > factIndexMaxRecordBytes {
			return factIndexSignature{}, size, errFactIndexBudget
		}
	}
	if size > factIndexMaxRecordBytes {
		return factIndexSignature{}, size, errFactIndexBudget
	}
	return sha256.Sum256([]byte(factSearchText(record))), size, nil
}

func factIndexRecordSignature(record factRecord) (factIndexSignature, error) {
	signature, _, err := factIndexLexicalSignature(record)
	return signature, err
}

// The revision covers the complete ordered lexical input and its scope, not a
// record payload snapshot. Canonical loading and selection are never bypassed.
// Metadata-only writes can therefore reuse preparation without stale results.
func factIndexSourceRevision(ctx context.Context, scope string, source []factRecord) (string, []factIndexSignature, error) {
	if strings.TrimSpace(scope) == "" || len(scope) > 4096 {
		return "", nil, errFactIndexUnsafe
	}
	if len(source) > factIndexMaxDocuments {
		return "", nil, errFactIndexBudget
	}
	h := sha256.New()
	header := struct {
		Schema, Tokenizer, BudgetTerms int
		BudgetBytes                    int64
		Scope                          string
	}{factIndexSchemaVersion, factIndexTokenizerVersion, factIndexMaxTerms, factIndexMaxBytes, scope}
	if err := json.NewEncoder(h).Encode(header); err != nil {
		return "", nil, err
	}
	signatures := make([]factIndexSignature, len(source))
	var total int64
	for i := range source {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		signature, size, err := factIndexLexicalSignature(source[i])
		if err != nil {
			return "", nil, err
		}
		total += size
		if total > factIndexMaxSourceBytes {
			return "", nil, errFactIndexBudget
		}
		signatures[i] = signature
		_, _ = h.Write(signature[:])
	}
	return hex.EncodeToString(h.Sum(nil)), signatures, nil
}

func factIndexHexDigest(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil && strings.ToLower(value) == value
}

func factIndexHeader(digest string, kind byte) ([]byte, error) {
	if !factIndexHexDigest(digest) {
		return nil, errFactIndexUnsafe
	}
	data := append([]byte(factIndexMagic), digest...)
	return append(data, kind), nil
}

func sealFactIndex(data []byte) []byte {
	digest := sha256.Sum256(data)
	return append(data, digest[:]...)
}

func prepareFactIndex(ctx context.Context, digest string, source []factRecord, signatures []factIndexSignature) (*factPreparedIndex, []byte, error) {
	if len(source) != len(signatures) || len(source) > factIndexMaxDocuments {
		return nil, nil, errFactIndexBudget
	}
	data, err := factIndexHeader(digest, factIndexDataKind)
	if err != nil {
		return nil, nil, err
	}
	// Keep one pending document count per term instead of allocating a count
	// map for each fact. Encode it when that term reaches the next document.
	type termPostings struct {
		data      []byte
		document  int
		previous  int
		frequency int
	}
	terms := make(map[string]int)
	var postings []termPostings
	lengths := make([]int, len(source))
	postingBytes := 0
	for i := range source {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		tokens := factSearchTokens(source[i])
		lengths[i] = len(tokens)
		for _, term := range tokens {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			position, exists := terms[term]
			if !exists {
				// A short term must not retain the whole normalized fact.
				term = strings.Clone(term)
				position = len(postings)
				terms[term] = position
				postings = append(postings, termPostings{document: -1, previous: -1})
			}
			posting := &postings[position]
			if posting.document != i {
				if posting.document >= 0 {
					before := len(posting.data)
					posting.data = binary.AppendUvarint(posting.data, uint64(posting.document-posting.previous))
					posting.data = binary.AppendUvarint(posting.data, uint64(posting.frequency))
					postingBytes += len(posting.data) - before
					posting.previous = posting.document
				}
				posting.document = i
				posting.frequency = 0
			}
			posting.frequency++
			if len(terms) > factIndexMaxTerms || int64(postingBytes) > factIndexMaxBytes {
				return nil, nil, errFactIndexBudget
			}
		}
	}
	keys := make([]string, 0, len(terms))
	for term := range terms {
		keys = append(keys, term)
	}
	sort.Strings(keys)
	data = binary.AppendUvarint(data, uint64(len(lengths)))
	for _, length := range lengths {
		data = binary.AppendUvarint(data, uint64(length))
	}
	data = binary.AppendUvarint(data, uint64(len(keys)))
	spans := make([][2]uint32, len(keys))
	for i, term := range keys {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		pending := &postings[terms[term]]
		pending.data = binary.AppendUvarint(pending.data, uint64(pending.document-pending.previous))
		pending.data = binary.AppendUvarint(pending.data, uint64(pending.frequency))
		posting := pending.data
		if int64(len(data)+len(term)+len(posting)+2*binary.MaxVarintLen64+sha256.Size) > factIndexMaxBytes {
			return nil, nil, errFactIndexBudget
		}
		data = binary.AppendUvarint(data, uint64(len(term)))
		data = append(data, term...)
		data = binary.AppendUvarint(data, uint64(len(posting)))
		start := len(data)
		data = append(data, posting...)
		spans[i] = [2]uint32{uint32(start), uint32(len(data))}
	}
	data = sealFactIndex(data)
	index := &factPreparedIndex{signatures: signatures, lengths: lengths, terms: keys, spans: spans, data: data[:len(data)-sha256.Size], generation: digest}
	return index, data, ctx.Err()
}

type factIndexDecoder struct {
	data []byte
	err  error
}

func (r *factIndexDecoder) number(max uint64) uint64 {
	if r.err != nil {
		return 0
	}
	value, n := binary.Uvarint(r.data)
	if n <= 0 || value > max {
		r.err = errFactIndexCorrupt
		return 0
	}
	r.data = r.data[n:]
	return value
}

// Counts are bounded before allocation; byte spans are checked before slicing.
// No general-purpose object decoder or cached record hydration is involved.
func decodeFactIndex(ctx context.Context, raw []byte, digest string, signatures []factIndexSignature) (*factPreparedIndex, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	headerSize := len(factIndexMagic) + sha256.Size*2 + 1
	if int64(len(raw)) > factIndexMaxBytes || len(signatures) > factIndexMaxDocuments {
		return nil, errFactIndexBudget
	}
	if len(raw) < headerSize+sha256.Size || !factIndexHexDigest(digest) {
		return nil, errFactIndexCorrupt
	}
	body, checksum := raw[:len(raw)-sha256.Size], raw[len(raw)-sha256.Size:]
	sum := sha256.Sum256(body)
	if !bytes.Equal(sum[:], checksum) || string(body[:len(factIndexMagic)]) != factIndexMagic || string(body[len(factIndexMagic):headerSize-1]) != digest {
		return nil, errFactIndexCorrupt
	}
	kind := body[headerSize-1]
	if kind == factIndexBudgetKind && len(body) == headerSize {
		return nil, errFactIndexOverBudget
	}
	if kind != factIndexDataKind {
		return nil, errFactIndexCorrupt
	}
	reader := factIndexDecoder{data: body[headerSize:]}
	count := reader.number(factIndexMaxDocuments)
	if reader.err != nil || count != uint64(len(signatures)) || count > uint64(len(reader.data)) {
		return nil, errFactIndexCorrupt
	}
	index := &factPreparedIndex{signatures: signatures, lengths: make([]int, len(signatures)), data: body, generation: digest, reused: true}
	for i := range index.lengths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		index.lengths[i] = int(reader.number(2 * factIndexMaxRecordBytes))
	}
	count = reader.number(factIndexMaxTerms)
	if reader.err != nil || count > uint64(len(reader.data)/5) {
		return nil, errFactIndexCorrupt
	}
	index.terms = make([]string, int(count))
	index.spans = make([][2]uint32, int(count))
	for i := range index.terms {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		length := reader.number(uint64(len(reader.data)))
		if reader.err != nil || length == 0 || length > uint64(len(reader.data)) || !utf8.Valid(reader.data[:int(length)]) {
			return nil, errFactIndexCorrupt
		}
		index.terms[i] = string(reader.data[:int(length)])
		reader.data = reader.data[int(length):]
		if i > 0 && index.terms[i] <= index.terms[i-1] {
			return nil, errFactIndexCorrupt
		}
		length = reader.number(uint64(len(reader.data)))
		if reader.err != nil || length < 2 || length > uint64(len(reader.data)) {
			return nil, errFactIndexCorrupt
		}
		start := len(body) - len(reader.data)
		index.spans[i] = [2]uint32{uint32(start), uint32(start + int(length))}
		reader.data = reader.data[int(length):]
	}
	if reader.err != nil || len(reader.data) != 0 {
		return nil, errFactIndexCorrupt
	}
	return index, ctx.Err()
}

func (index *factPreparedIndex) postings(ctx context.Context, term string) ([]factIndexPosting, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	position := sort.SearchStrings(index.terms, term)
	if position == len(index.terms) || index.terms[position] != term {
		return nil, nil
	}
	span := index.spans[position]
	reader := factIndexDecoder{data: index.data[span[0]:span[1]]}
	postings := make([]factIndexPosting, 0)
	previous := -1
	for len(reader.data) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		delta := reader.number(uint64(len(index.lengths)))
		document := previous + int(delta)
		if reader.err != nil || delta == 0 || document >= len(index.lengths) {
			return nil, fmt.Errorf("%w: posting document", errFactIndexCorrupt)
		}
		frequency := reader.number(uint64(index.lengths[document]))
		if reader.err != nil || frequency == 0 {
			return nil, fmt.Errorf("%w: posting frequency", errFactIndexCorrupt)
		}
		postings = append(postings, factIndexPosting{Document: document, Frequency: int(frequency)})
		previous = document
	}
	return postings, ctx.Err()
}
