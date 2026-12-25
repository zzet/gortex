package resolver

import (
	"bufio"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/zzet/gortex/internal/graph"
)

const (
	// Keep at most one compact replay page in memory. Larger legacy frontiers
	// spill behind the same identity boundary instead of paying temp-file and
	// gob setup for every small in-memory graph.
	resolveSpoolBufferBytes = 256 << 10
	resolveSpoolInlineBytes = 256 << 10
)

type unresolvedEdgeRecord struct {
	From     string
	To       string
	Kind     graph.EdgeKind
	FilePath string
	Line     int
}

// unresolvedSpoolBucket stores one phase of a legacy store's unresolved edge
// identities. Up to one bounded page stays inline; larger frontiers spill to
// a temporary gob file.
type unresolvedSpoolBucket struct {
	records []unresolvedEdgeRecord
	readAt  int
	bytes   int
	file    *os.File
	writer  *bufio.Writer
	encoder *gob.Encoder
	decoder *gob.Decoder
	count   int
}

func (b *unresolvedSpoolBucket) append(record unresolvedEdgeRecord, tempPattern string) error {
	recordBytes := unresolvedEdgeRecordSize(record)
	if b.file == nil && len(b.records) < resolvePendingPageRows && b.bytes+recordBytes <= resolveSpoolInlineBytes {
		b.records = append(b.records, record)
		b.bytes += recordBytes
		b.count++
		return nil
	}
	if b.file == nil {
		if err := b.spill(tempPattern); err != nil {
			return err
		}
	}
	if err := b.encoder.Encode(&record); err != nil {
		return err
	}
	b.count++
	return nil
}

func (b *unresolvedSpoolBucket) spill(tempPattern string) error {
	file, err := os.CreateTemp("", tempPattern)
	if err != nil {
		return err
	}
	b.file = file
	b.writer = bufio.NewWriterSize(file, resolveSpoolBufferBytes)
	b.encoder = gob.NewEncoder(b.writer)
	for i := range b.records {
		if err := b.encoder.Encode(&b.records[i]); err != nil {
			return err
		}
	}
	b.records = nil
	b.bytes = 0
	return nil
}

func (b *unresolvedSpoolBucket) beginRead() error {
	if b.file == nil {
		return nil
	}
	if err := b.writer.Flush(); err != nil {
		return err
	}
	if _, err := b.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	b.decoder = gob.NewDecoder(bufio.NewReaderSize(b.file, resolveSpoolBufferBytes))
	return nil
}

func (b *unresolvedSpoolBucket) close() {
	b.records = nil
	b.bytes = 0
	if b.file != nil {
		if b.writer != nil {
			_ = b.writer.Flush()
		}
		name := b.file.Name()
		_ = b.file.Close()
		_ = os.Remove(name)
		b.file = nil
		b.writer = nil
		b.encoder = nil
		b.decoder = nil
	}
}

func (b *unresolvedSpoolBucket) remaining() int {
	return b.count - b.readAt
}

func (b *unresolvedSpoolBucket) nextRecords(maxRows, maxBytes int) ([]unresolvedEdgeRecord, error) {
	if b.readAt >= b.count {
		return nil, nil
	}
	if b.file == nil {
		start := b.readAt
		bytesUsed := 0
		for b.readAt < len(b.records) && b.readAt-start < maxRows && (b.readAt == start || bytesUsed < maxBytes) {
			bytesUsed += unresolvedEdgeRecordSize(b.records[b.readAt])
			b.readAt++
		}
		return b.records[start:b.readAt], nil
	}
	remaining := b.count - b.readAt
	targetRows := min(maxRows, remaining)
	records := make([]unresolvedEdgeRecord, 0, targetRows)
	bytesUsed := 0
	for len(records) < targetRows && (len(records) == 0 || bytesUsed < maxBytes) {
		var record unresolvedEdgeRecord
		if err := b.decoder.Decode(&record); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("unresolved edge spool ended after %d of %d records: %w", b.readAt+len(records), b.count, io.ErrUnexpectedEOF)
			}
			return nil, err
		}
		records = append(records, record)
		bytesUsed += unresolvedEdgeRecordSize(record)
	}
	b.readAt += len(records)
	return records, nil
}

// unresolvedLegacySpool gives stores without a native high-water pager the
// same stable pass boundary without a pointer snapshot. The initial predicate
// iterator is drained into compact identities before mutations begin; replay
// rehydrates each bounded page with one batched site lookup. EdgeImports
// records are partitioned into their own bucket and replayed ahead of all
// non-import records with a strict phase/page boundary.
type unresolvedLegacySpool struct {
	unresolvedSpoolBucket // non-import records; embedded for existing test field inspection
	imports               unresolvedSpoolBucket
	store                 graph.Store
	count                 int
}

func newUnresolvedLegacySpoolContext(ctx context.Context, store graph.Store) (*unresolvedLegacySpool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spool := &unresolvedLegacySpool{store: store}
	for edge := range store.EdgesWithUnresolvedTarget() {
		if err := ctx.Err(); err != nil {
			spool.close()
			return nil, err
		}
		if edge == nil {
			continue
		}
		record := unresolvedEdgeRecord{
			From: edge.From, To: edge.To, Kind: edge.Kind,
			FilePath: edge.FilePath, Line: edge.Line,
		}
		var err error
		if record.Kind == graph.EdgeImports {
			err = spool.imports.append(record, "gortex-unresolved-imports-*")
		} else {
			err = spool.unresolvedSpoolBucket.append(record, "gortex-unresolved-*")
		}
		if err != nil {
			spool.close()
			return nil, err
		}
		spool.count++
	}
	if err := spool.imports.beginRead(); err != nil {
		spool.close()
		return nil, err
	}
	if err := spool.unresolvedSpoolBucket.beginRead(); err != nil {
		spool.close()
		return nil, err
	}
	return spool, nil
}

func unresolvedEdgeRecordSize(record unresolvedEdgeRecord) int {
	return 96 + len(record.From) + len(record.To) + len(record.Kind) + len(record.FilePath)
}

func (s *unresolvedLegacySpool) close() {
	if s == nil {
		return
	}
	s.imports.close()
	s.unresolvedSpoolBucket.close()
}

func (s *unresolvedLegacySpool) nextPage(maxRows, maxBytes int) ([]*graph.Edge, bool, bool, error) {
	if maxRows <= 0 {
		maxRows = resolvePendingPageRows
	}
	if maxBytes <= 0 {
		maxBytes = resolvePendingPageBytes
	}
	if s.imports.remaining() > 0 {
		records, err := s.imports.nextRecords(maxRows, maxBytes)
		if err != nil {
			return nil, true, false, err
		}
		edges := s.rehydrate(records)
		if s.imports.remaining() == 0 {
			s.imports.close()
		}
		exhausted := s.imports.remaining() == 0 && s.unresolvedSpoolBucket.remaining() == 0
		return edges, true, exhausted, nil
	}
	if s.unresolvedSpoolBucket.remaining() <= 0 {
		return nil, false, true, nil
	}
	records, err := s.unresolvedSpoolBucket.nextRecords(maxRows, maxBytes)
	if err != nil {
		return nil, false, false, err
	}
	edges := s.rehydrate(records)
	exhausted := s.unresolvedSpoolBucket.remaining() == 0
	return edges, false, exhausted, nil
}

func (s *unresolvedLegacySpool) rehydrate(records []unresolvedEdgeRecord) []*graph.Edge {
	sites := make([]graph.EdgeSite, 0, len(records))
	for _, record := range records {
		sites = append(sites, graph.EdgeSite{From: record.From, Line: record.Line, Kind: record.Kind})
	}
	var candidates graph.EdgeCandidateSet
	if memory, ok := s.store.(*graph.Graph); ok {
		// Rehydration probes exactly the site keys requested above, so
		// the shadow need not build their companion buckets.
		candidates = memory.GetRequestedEdgeSites(sites)
	} else {
		candidates = s.store.GetEdgeCandidates(nil, sites)
	}
	edges := make([]*graph.Edge, 0, len(records))
	for _, record := range records {
		for _, edge := range candidates.Site(record.From, record.Line, record.Kind) {
			if edge != nil && edge.To == record.To && edge.FilePath == record.FilePath {
				edges = append(edges, edge)
				break
			}
		}
	}
	return edges
}
