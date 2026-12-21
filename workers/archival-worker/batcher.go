package main

import (
	"fmt"
	"sort"
	"time"
)

// bufferKey is the archival unit. A buffer holds events of exactly one
// tenant, one occurred_at date and one Kafka partition:
//
//   - one tenant + one date → one "tenant_id=…/date=…/" prefix, and a
//     file can never mix tenants (decision D4);
//   - one partition → the file's contents are a well-defined slice of
//     that partition, so the object name can be derived from Kafka
//     coordinates (decision D5) and offset commits can be computed per
//     partition. Task 12 keys records by hash(tenant_id, model_id), so a
//     tenant's model always lands on one partition.
type bufferKey struct {
	TenantID  string
	Date      string
	Partition int32
}

type buffer struct {
	key         bufferKey
	rows        []archiveRow
	labels      []labelRow // ground_truth mode (Task 27); a buffer holds one kind
	firstOffset int64
	lastOffset  int64
	openedAt    time.Time
}

// batcher groups records into buffers and tracks, per partition, which
// offset is safe to commit. It does no I/O and is not goroutine-safe;
// the worker serializes access.
type batcher struct {
	maxEvents int
	interval  time.Duration
	// total counts the rows held in all buffers (r7: kept as a counter so
	// the worker can cap memory across tenants and dates cheaply).
	total   int
	buffers map[bufferKey]*buffer
	// next[p] = offset after the last record of partition p that was
	// accepted into a buffer (or flushed). Records never accepted —
	// including an invalid record — never advance it.
	next map[int32]int64
	// committed[p] = last offset successfully committed for p.
	committed map[int32]int64
}

func newBatcher(maxEvents int, interval time.Duration) *batcher {
	return &batcher{
		maxEvents: maxEvents,
		interval:  interval,
		buffers:   map[bufferKey]*buffer{},
		next:      map[int32]int64{},
		committed: map[int32]int64{},
	}
}

// add appends a row. It returns the buffer's key and whether the buffer
// reached the size threshold (and so must be flushed now).
func (b *batcher) add(key bufferKey, row archiveRow, offset int64, now time.Time) (full bool) {
	buf := b.open(key, offset, now)
	buf.rows = append(buf.rows, row)
	return b.track(buf, key, offset)
}

// addLabel is add for the ground_truth mode (Task 27).
func (b *batcher) addLabel(key bufferKey, row labelRow, offset int64, now time.Time) (full bool) {
	buf := b.open(key, offset, now)
	buf.labels = append(buf.labels, row)
	return b.track(buf, key, offset)
}

func (b *batcher) open(key bufferKey, offset int64, now time.Time) *buffer {
	buf, ok := b.buffers[key]
	if !ok {
		buf = &buffer{key: key, firstOffset: offset, openedAt: now}
		b.buffers[key] = buf
	}
	return buf
}

// size is the number of rows a buffer holds.
func (buf *buffer) size() int { return len(buf.rows) + len(buf.labels) }

func (b *batcher) track(buf *buffer, key bufferKey, offset int64) (full bool) {
	b.total++
	buf.lastOffset = offset
	if _, ok := b.committed[key.Partition]; !ok {
		// The first offset this worker sees for a partition is where the
		// group resumed, i.e. already the committed position: only
		// progress beyond it is worth committing.
		b.committed[key.Partition] = offset
	}
	if n, ok := b.next[key.Partition]; !ok || offset+1 > n {
		b.next[key.Partition] = offset + 1
	}
	return buf.size() >= b.maxEvents
}

// due returns, in deterministic order, the buffers whose age has reached
// the flush interval.
func (b *batcher) due(now time.Time) []bufferKey {
	var keys []bufferKey
	for k, buf := range b.buffers {
		if now.Sub(buf.openedAt) >= b.interval {
			keys = append(keys, k)
		}
	}
	sortKeys(keys)
	return keys
}

func (b *batcher) allKeys() []bufferKey {
	keys := make([]bufferKey, 0, len(b.buffers))
	for k := range b.buffers {
		keys = append(keys, k)
	}
	sortKeys(keys)
	return keys
}

func (b *batcher) keysForPartitions(parts map[int32]bool) []bufferKey {
	var keys []bufferKey
	for k := range b.buffers {
		if parts[k.Partition] {
			keys = append(keys, k)
		}
	}
	sortKeys(keys)
	return keys
}

func (b *batcher) remove(key bufferKey) {
	if buf, ok := b.buffers[key]; ok {
		b.total -= buf.size()
		delete(b.buffers, key)
	}
}

// pending is the number of rows held in all buffers.
func (b *batcher) pending() int { return b.total }

// committable returns, for each partition, the offset that may now be
// committed: the lowest first-offset among that partition's unflushed
// buffers, or next[p] if none remain. Everything below it is durably in
// object storage. Only offsets above the last commit are returned.
func (b *batcher) committable() map[int32]int64 {
	out := map[int32]int64{}
	for p, n := range b.next {
		w := n
		for k, buf := range b.buffers {
			if k.Partition == p && buf.firstOffset < w {
				w = buf.firstOffset
			}
		}
		if c, ok := b.committed[p]; !ok || w > c {
			out[p] = w
		}
	}
	return out
}

func (b *batcher) markCommitted(offsets map[int32]int64) {
	for p, o := range offsets {
		if c, ok := b.committed[p]; !ok || o > c {
			b.committed[p] = o
		}
	}
}

// dropPartitions forgets all state for partitions this worker no longer
// owns. Dropped buffers are NOT committed, so the new owner re-reads
// those records from the last commit.
func (b *batcher) dropPartitions(parts map[int32]bool) int {
	dropped := 0
	for k, buf := range b.buffers {
		if parts[k.Partition] {
			dropped += buf.size()
			b.total -= buf.size()
			delete(b.buffers, k)
		}
	}
	for p := range parts {
		delete(b.next, p)
		delete(b.committed, p)
	}
	return dropped
}

func sortKeys(keys []bufferKey) {
	sort.Slice(keys, func(i, j int) bool {
		a, c := keys[i], keys[j]
		if a.Partition != c.Partition {
			return a.Partition < c.Partition
		}
		if a.TenantID != c.TenantID {
			return a.TenantID < c.TenantID
		}
		return a.Date < c.Date
	})
}

// objectKey is the deterministic object identity for a buffer:
//
//	<root>tenant_id=<tenant>/date=<YYYY-MM-DD>/<topic>-p<partition>-<firstOffset>-<lastOffset>.parquet
//
// where <root> is "" for predictions and "ground_truth/" for labels
// (archiveRoot, Task 27).
//
// with partition zero-padded to 5 digits and offsets to 20, so keys sort
// in offset order. It depends only on the tenant, the occurred_at date
// and the Kafka coordinates of the records in the file — never on the
// clock or randomness — so re-archiving the same records as the same
// archival unit overwrites the same object instead of adding a copy.
func objectKey(key bufferKey, topic string, firstOffset, lastOffset int64) (string, error) {
	if err := validatePathComponents(key.TenantID, key.Date); err != nil {
		return "", err
	}
	switch {
	case archiveRoot == "" && topic == PredictionsRawTopic:
	case archiveRoot == GroundTruthRoot && topic == GroundTruthRawTopic:
	default:
		return "", fmt.Errorf("invalid kafka coordinates for object key")
	}
	if key.Partition < 0 || firstOffset < 0 || lastOffset < firstOffset {
		return "", fmt.Errorf("invalid kafka coordinates for object key")
	}
	return fmt.Sprintf("%stenant_id=%s/date=%s/%s-p%05d-%020d-%020d.parquet",
		archiveRoot, key.TenantID, key.Date, topic, key.Partition, firstOffset, lastOffset), nil
}
