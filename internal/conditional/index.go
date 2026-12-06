// Package conditional owns conditional formatting expression parsing, pure
// evaluation, cost-based strategy planning, sliding-window aggregation, and
// immutable worksheet-scoped conditional statistics disk caches.
package conditional

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"time"

	"excellens/internal/excelformula"
	"excellens/internal/formats"

	bolt "go.etcd.io/bbolt"
	bbolterrors "go.etcd.io/bbolt/errors"
)

type Value struct {
	Number  *big.Rat
	Fault   string
	Unknown bool
}

type Result struct {
	Count, First int
	Value
}

// IndexState classifies the on-disk state of a conditional statistics file.
type IndexState uint8

const (
	StateReady IndexState = iota + 1
	StateMissing
	StateDamaged
)

// Each viewport reuses one read-only transaction on the immutable file.
type indexPlan struct {
	values, issues *bolt.Bucket
	cursor         *bolt.Cursor
	firstIssue     int
	issue          Result
	ordered        bool
	countOnly      bool
}

type Index struct {
	plans []indexPlan
	mu    sync.Mutex
	path  string
	db    *bolt.DB
	tx    *bolt.Tx
}

func (i *Index) Close() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.tx == nil {
		return nil
	}
	err := i.tx.Rollback()
	i.tx = nil
	i.plans = nil
	closeErr := i.db.Close()
	if i.path != "" {
		unpinReader(i.path)
		i.path = ""
	}
	return errors.Join(err, closeErr)
}

func (i *Index) view(id int, read func(*indexPlan) error) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.tx == nil {
		return errors.New("条件统计读取已结束")
	}
	if id < 0 || id >= len(i.plans) {
		return errors.New("条件统计方案不存在")
	}
	return read(&i.plans[id])
}

var slots [32]chan struct{}

func init() {
	for i := range slots {
		slots[i] = make(chan struct{}, 1)
	}
}

var meta = []byte("metadata")
var errIncomplete = errors.New("条件统计索引不完整")

var (
	ErrMissing        = errors.New("条件统计索引尚未建立")
	ErrDamaged        = errors.New("条件统计索引已损坏")
	ErrDiskLimit      = errors.New("条件统计索引达到磁盘容量上限")
	ErrBudgetExceeded = errors.New("条件统计缓存达到全局容量预算，可在「本地数据」中调高上限或清理闲置缓存")
)

func bucketID(id int) []byte { return binary.BigEndian.AppendUint32(nil, uint32(id)) }
func rowKey(row int) []byte  { return binary.BigEndian.AppendUint32(nil, uint32(row)) }

func isDamagedBoltError(err error) bool {
	return errors.Is(err, errIncomplete) ||
		errors.Is(err, bbolterrors.ErrInvalid) ||
		errors.Is(err, bbolterrors.ErrChecksum) ||
		errors.Is(err, bbolterrors.ErrVersionMismatch) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF)
}

func openReadPinned(file, key string, plans int) (*Index, error) {
	db, err := bolt.Open(file, 0600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin(false)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	idx := &Index{path: file, db: db, tx: tx}
	b := tx.Bucket(meta)
	if b == nil {
		_ = idx.Close()
		return nil, errIncomplete
	}
	v2 := bytes.Equal(b.Get([]byte("complete-v2")), []byte(key))
	if !v2 && !bytes.Equal(b.Get([]byte("complete")), []byte(key)) {
		_ = idx.Close()
		return nil, errIncomplete
	}
	idx.plans = make([]indexPlan, plans)
	var aliasTarget []int
	for id := range idx.plans {
		bucket := tx.Bucket(bucketID(id))
		if bucket == nil {
			_ = idx.Close()
			return nil, errIncomplete
		}
		if rawAlias := bucket.Get([]byte("alias")); rawAlias != nil {
			if !v2 || len(rawAlias) != 4 {
				_ = idx.Close()
				return nil, errIncomplete
			}
			target := int(binary.BigEndian.Uint32(rawAlias))
			if target < 0 || target >= plans || target == id {
				_ = idx.Close()
				return nil, errIncomplete
			}
			if aliasTarget == nil {
				aliasTarget = make([]int, plans)
				for j := range aliasTarget {
					aliasTarget[j] = -1
				}
			}
			aliasTarget[id] = target
		}
		p := &idx.plans[id]
		p.values, p.issues = bucket.Bucket([]byte("values")), bucket.Bucket([]byte("issues"))
		if p.values == nil || p.issues == nil {
			_ = idx.Close()
			return nil, errIncomplete
		}
		p.cursor = p.values.Cursor()
		p.cursor.First() // pre-allocate cursor traversal stack once
		p.ordered = bucket.Get([]byte("ordered")) != nil
		if pos, value := p.issues.Cursor().First(); pos != nil {
			if len(pos) != 4 {
				_ = idx.Close()
				return nil, errIncomplete
			}
			p.firstIssue = int(binary.BigEndian.Uint32(pos))
			p.issue, err = decode(value)
			if err != nil || p.firstIssue != p.issue.First || p.firstIssue < 1 || p.issue.Fault == "" {
				_ = idx.Close()
				return nil, errIncomplete
			}
		}
	}
	for id, target := range aliasTarget {
		if target < 0 {
			continue
		}
		if aliasTarget[target] >= 0 {
			_ = idx.Close()
			return nil, errIncomplete
		}
		t := &idx.plans[target]
		idx.plans[id].values = t.values
		idx.plans[id].cursor = t.cursor
		idx.plans[id].issues = t.issues
		idx.plans[id].firstIssue = t.firstIssue
		idx.plans[id].issue = t.issue
		idx.plans[id].countOnly = true
	}
	return idx, nil
}

// OpenExisting opens a verified read-only statistics index without ever triggering
// a rebuild. Foreground viewport reads use this so damaged or absent caches never
// stall scrolling.
func OpenExisting(file, key string, plans int) (*Index, error) {
	pinReader(file)
	pinned := true
	defer func() {
		if pinned {
			unpinReader(file)
		}
	}()
	st, err := os.Stat(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrMissing
		}
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("条件统计缓存不是普通文件")
	}
	if st.Size() == 0 {
		return nil, ErrDamaged
	}
	if st.Size() > formats.ConditionalStatsDiskBytes {
		return nil, ErrDiskLimit
	}
	idx, err := openReadPinned(file, key, plans)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrMissing
		}
		if isDamagedBoltError(err) {
			return nil, ErrDamaged
		}
		return nil, err
	}
	pinned = false // ownership transferred to idx.Close()
	touchAccess(file, st)
	return idx, nil
}

// Check verifies whether file is present, readable, and matches key and plans.
// Zero-byte or corrupted files are reported as StateDamaged so background tasks
// rebuild them cleanly before foreground reads depend on them.
func Check(file, key string, plans int) (IndexState, error) {
	idx, err := OpenExisting(file, key, plans)
	if err == nil {
		_ = idx.Close()
		return StateReady, nil
	}
	if errors.Is(err, ErrMissing) {
		return StateMissing, nil
	}
	if errors.Is(err, ErrDamaged) {
		return StateDamaged, nil
	}
	return StateMissing, err
}

// Open publishes a completed temporary database on the same volume without a
// cross-workbook budget cap. Call Build to enforce global cache capacity budgets.
func Open(ctx context.Context, file, key string, plans int, build func(*Writer) error) (*Index, bool, error) {
	return Build(ctx, file, key, plans, build, nil)
}

// Build verifies an existing index or builds and atomically publishes a new one
// while enforcing single-file and optional cross-workbook cumulative capacity budgets.
func Build(ctx context.Context, file, key string, plans int, build func(*Writer) error, policy *BudgetPolicy) (*Index, bool, error) {
	return buildIndex(ctx, file, key, plans, build, policy, true)
}

// BuildToFile verifies an existing index or builds and atomically publishes a new one
// without opening a read-only handle afterward. Background preparation tasks use this
// to avoid an unnecessary mmap/verify/close cycle after publishing.
func BuildToFile(ctx context.Context, file, key string, plans int, build func(*Writer) error, policy *BudgetPolicy) (bool, error) {
	_, built, err := buildIndex(ctx, file, key, plans, build, policy, false)
	return built, err
}

func buildIndex(ctx context.Context, file, key string, plans int, build func(*Writer) error, policy *BudgetPolicy, keepOpen bool) (*Index, bool, error) {
	slot := slots[crc32.ChecksumIEEE([]byte(file))%uint32(len(slots))]
	select {
	case slot <- struct{}{}:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	defer func() { <-slot }()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if idx, err := OpenExisting(file, key, plans); err == nil {
		if keepOpen {
			return idx, false, nil
		}
		_ = idx.Close()
		return nil, false, nil
	} else if !errors.Is(err, ErrMissing) && !errors.Is(err, ErrDamaged) {
		return nil, false, err
	}
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, false, err
	}
	pinBuild(file)
	defer unpinBuild(file)

	cacheMu.Lock()
	f, err := os.CreateTemp(dir, ".conditional-*.tmp")
	if err == nil {
		activeBuilds[cacheFileKey(f.Name())]++
	}
	cacheMu.Unlock()
	if err != nil {
		return nil, false, err
	}
	tmp := f.Name()
	defer func() {
		_ = os.Remove(tmp)
		unpinBuild(tmp)
	}()
	if err = f.Close(); err != nil {
		return nil, false, err
	}
	maxBytes := formats.ConditionalStatsDiskBytes
	if policy != nil && policy.BudgetBytes > 0 && policy.BudgetBytes < maxBytes {
		maxBytes = policy.BudgetBytes
	}
	err = writeIndex(ctx, tmp, key, plans, maxBytes, build)
	if err != nil {
		if policy != nil && policy.BudgetBytes > 0 && errors.Is(err, ErrDiskLimit) && maxBytes == policy.BudgetBytes && policy.BudgetBytes < formats.ConditionalStatsDiskBytes {
			return nil, false, ErrBudgetExceeded
		}
		return nil, false, err
	}
	if err = ctx.Err(); err != nil {
		return nil, false, err
	}
	st, err := os.Stat(tmp)
	if err != nil {
		return nil, false, err
	}
	if err = publishIndex(ctx, tmp, file, st.Size(), policy); err != nil {
		if ctx.Err() == nil {
			if idx, reopen := OpenExisting(file, key, plans); reopen == nil {
				if keepOpen {
					return idx, false, nil
				}
				_ = idx.Close()
				return nil, false, nil
			}
		}
		return nil, false, err
	}
	if !keepOpen {
		touchAccess(file, nil)
		return nil, true, nil
	}
	idx, err := OpenExisting(file, key, plans)
	return idx, true, err
}

// Keep the budget decision and publication atomic across independent sheet builders.
func publishIndex(ctx context.Context, tmp, file string, size int64, policy *BudgetPolicy) error {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if policy != nil && policy.BudgetBytes > 0 {
		effective := *policy
		if effective.Dir == "" {
			effective.Dir = filepath.Dir(file)
		}
		if _, err := enforceBudgetLocked(effective, size, filepath.Base(file)); err != nil {
			return err
		}
	}
	return os.Rename(tmp, file)
}

type Writer struct {
	values, issues         []*bolt.Bucket
	groups                 []groupTable
	groupBytes, groupLimit int
	spillValTmp            []byte
	spillValChunk          []byte
	dirty                  bool
	dbPath                 string
	db                     *bolt.DB
	tx                     *bolt.Tx
	ctx                    context.Context
	maxBytes               int64
	rows                   int
	aliases                []int
	hasAliases             bool
	sums                   []*big.Rat
	absolute               []*big.Rat
	denBits                []int
	unsafePrefix           []bool
}

func (w *Writer) setCountOnlyAlias(id, target int) {
	if w == nil || id < 0 || id >= len(w.values) || target < 0 || target >= len(w.values) || id == target {
		return
	}
	if w.aliases == nil {
		w.aliases = make([]int, len(w.values))
		for i := range w.aliases {
			w.aliases[i] = -1
		}
	}
	w.aliases[id] = target
	w.hasAliases = true
}

func (w *Writer) ensureDB(initialMmap int) error {
	if w.db != nil {
		return nil
	}
	db, err := bolt.Open(w.dbPath, 0600, &bolt.Options{
		NoSync:          true,
		NoGrowSync:      true,
		NoFreelistSync:  true,
		InitialMmapSize: initialMmap,
	})
	if err != nil {
		return err
	}
	tx, err := db.Begin(true)
	if err != nil {
		_ = db.Close()
		return err
	}
	if _, err = tx.CreateBucket(meta); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return err
	}
	for i := range w.values {
		b, err := tx.CreateBucket(bucketID(i))
		if err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}
		if w.values[i], err = b.CreateBucket([]byte("values")); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}
		if w.issues[i], err = b.CreateBucket([]byte("issues")); err != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return err
		}
	}
	w.db = db
	w.tx = tx
	return nil
}

func writeIndex(ctx context.Context, dbPath, key string, plans int, maxBytes int64, build func(*Writer) error) (err error) {
	if maxBytes <= 0 {
		maxBytes = formats.ConditionalStatsDiskBytes
	}
	w := &Writer{
		values:       make([]*bolt.Bucket, plans),
		issues:       make([]*bolt.Bucket, plans),
		groups:       make([]groupTable, plans),
		groupLimit:   formats.ConditionalStatsGroupBufferBytes,
		dirty:        false,
		dbPath:       dbPath,
		ctx:          ctx,
		maxBytes:     maxBytes,
		sums:         make([]*big.Rat, plans),
		absolute:     make([]*big.Rat, plans),
		denBits:      make([]int, plans),
		unsafePrefix: make([]bool, plans),
	}
	defer func() {
		if w.tx != nil {
			_ = w.tx.Rollback()
		}
		if w.db != nil {
			closeErr := w.db.Close()
			if err == nil {
				err = closeErr
			}
		}
	}()
	if err = build(w); err != nil {
		return err
	}
	if err = w.ctx.Err(); err != nil {
		return err
	}
	if err = w.flushGroups(false); err != nil {
		return err
	}
	if err = w.ensureDB(0); err != nil {
		return err
	}
	if w.hasAliases {
		for id, target := range w.aliases {
			if target >= 0 {
				if err = w.tx.Bucket(bucketID(id)).Put([]byte("alias"), bucketID(target)); err != nil {
					return err
				}
			}
		}
		if err = w.tx.Bucket(meta).Put([]byte("complete-v2"), []byte(key)); err != nil {
			return err
		}
	} else {
		if err = w.tx.Bucket(meta).Put([]byte("complete"), []byte(key)); err != nil {
			return err
		}
	}
	if err = w.commit(); err != nil {
		return err
	}
	return w.db.Sync()
}

func (w *Writer) commit() error {
	if w.tx.Size() > w.maxBytes {
		return ErrDiskLimit
	}
	err := w.tx.Commit()
	w.tx = nil
	if cap(w.spillValChunk) <= 64<<10 {
		w.spillValChunk = w.spillValChunk[:0]
	} else {
		w.spillValChunk = nil
	}
	if err != nil {
		return err
	}
	// Page allocation happens during Commit and may preallocate extra space.
	st, err := os.Stat(w.db.Path())
	if err != nil {
		return err
	}
	if st.Size() > w.maxBytes {
		return ErrDiskLimit
	}
	return nil
}

func (w *Writer) nextRow() error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	w.rows++
	if w.rows%2048 != 0 || !w.dirty {
		return nil
	}
	return w.rotate()
}

func (w *Writer) rotate() error {
	if err := w.commit(); err != nil {
		return err
	}
	var err error
	w.tx, err = w.db.Begin(true)
	if err != nil {
		return err
	}
	for id := range w.values {
		plan := w.tx.Bucket(bucketID(id))
		w.values[id] = plan.Bucket([]byte("values"))
		w.issues[id] = plan.Bucket([]byte("issues"))
	}
	w.dirty = false
	return nil
}

// All v1/v2 records, including buffered groups, share this wire header.
func appendRecordHeader(b []byte, count, first int, fault string, unknown bool) []byte {
	b = binary.AppendUvarint(b, uint64(count))
	b = binary.AppendUvarint(b, uint64(first))
	if fault != "" {
		if unknown {
			b = append(b, 'u')
		} else {
			b = append(b, 'e')
		}
		return append(b, fault...)
	}
	return append(b, 'n')
}

func encode(r Result) []byte {
	b := appendRecordHeader(make([]byte, 0, 24), r.Count, r.First, r.Fault, r.Unknown)
	if r.Fault == "" && r.Number != nil && r.Number.Sign() != 0 {
		b = append(b, r.Number.RatString()...)
	}
	return b
}

func parseInt64Bytes(b []byte) (int64, bool) {
	if len(b) == 0 || len(b) > 20 {
		return 0, false
	}
	i := 0
	neg := false
	if b[0] == '-' {
		neg = true
		i = 1
	}
	if i >= len(b) {
		return 0, false
	}
	var u uint64
	for ; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		if u > (math.MaxUint64-9)/10 {
			return 0, false
		}
		u = u*10 + uint64(c-'0')
	}
	if neg {
		if u > math.MaxInt64+1 {
			return 0, false
		}
		return -int64(u), true
	}
	if u > math.MaxInt64 {
		return 0, false
	}
	return int64(u), true
}

func decode(b []byte) (Result, error) {
	if b == nil {
		return Result{}, nil
	}
	count, n := binary.Uvarint(b)
	if n <= 0 {
		return Result{}, errors.New("条件统计计数损坏")
	}
	b = b[n:]
	first, n := binary.Uvarint(b)
	if n <= 0 || len(b) <= n || count > formats.ExcelRows || first > formats.ExcelRows {
		return Result{}, errors.New("条件统计位置损坏")
	}
	b = b[n:]
	r := Result{Count: int(count), First: int(first)}
	switch b[0] {
	case 'e', 'u':
		r.Fault = string(b[1:])
		r.Unknown = b[0] == 'u'
	case 'n':
		if len(b) > 1 {
			if iv, ok := parseInt64Bytes(b[1:]); ok {
				r.Number = big.NewRat(iv, 1)
			} else {
				r.Number, ok = new(big.Rat).SetString(string(b[1:]))
				if !ok {
					return Result{}, errors.New("条件统计数值损坏")
				}
			}
		}
	default:
		return Result{}, errors.New("条件统计值无效")
	}
	return r, nil
}

// decodeCountOnly reads Count and First from a shared group bucket record while
// isolating a count-only plan (e.g. COUNTIF) from sum-column values and faults.
func decodeCountOnly(b []byte) (Result, error) {
	if b == nil {
		return Result{}, nil
	}
	count, n := binary.Uvarint(b)
	if n <= 0 {
		return Result{}, errors.New("条件统计计数损坏")
	}
	b = b[n:]
	first, n := binary.Uvarint(b)
	if n <= 0 || len(b) <= n || count > formats.ExcelRows || first > formats.ExcelRows {
		return Result{}, errors.New("条件统计位置损坏")
	}
	b = b[n:]
	switch b[0] {
	case 'e', 'u', 'n':
		return Result{Count: int(count), First: int(first)}, nil
	default:
		return Result{}, errors.New("条件统计值无效")
	}
}

func (w *Writer) recordIssue(id, row int, v Value) error {
	if err := w.ensureDB(0); err != nil {
		return err
	}
	w.dirty = true
	return w.issues[id].Put(rowKey(row), encode(Result{First: row, Value: v}))
}

func (w *Writer) addPrefix(id, row int, v Value) error {
	if v.Fault != "" {
		return w.recordIssue(id, row, v)
	}
	if v.Number == nil || v.Number.Sign() == 0 {
		return nil
	}
	if err := w.ensureDB(0); err != nil {
		return err
	}
	if w.sums[id] == nil {
		w.sums[id] = new(big.Rat)
		w.absolute[id] = new(big.Rat)
	}
	// The difference of exact prefixes reproduces ordered binary addition
	// when every partial sum is representable on the same binary grid.
	if !w.unsafePrefix[id] {
		x := v.Number
		den := x.Denom()
		w.denBits[id] = max(w.denBits[id], den.BitLen()-1)
		total := w.absolute[id]
		total.Add(total, new(big.Rat).Abs(x))
		if den.BitLen() != int(den.TrailingZeroBits())+1 || total.Num().BitLen()+w.denBits[id]-(total.Denom().BitLen()-1) > 53 {
			w.unsafePrefix[id] = true
			if err := w.tx.Bucket(bucketID(id)).Put([]byte("ordered"), []byte{1}); err != nil {
				return err
			}
		}
	}
	sum := w.sums[id]
	sum.Add(sum, v.Number)
	w.dirty = true
	w.values[id].FillPercent = 1.0
	return w.values[id].Put(rowKey(row), encode(Result{Value: Value{Number: sum}}))
}

// LookupResult holds a decoded group or match lookup without allocating *big.Rat.
type LookupResult struct {
	Count, First int
	Sum          float64
	Fault        string
	Unknown      bool
}

func decodeFloat(b []byte, countOnly bool) (LookupResult, error) {
	if b == nil {
		return LookupResult{}, nil
	}
	count, n := binary.Uvarint(b)
	if n <= 0 {
		return LookupResult{}, errors.New("条件统计计数损坏")
	}
	b = b[n:]
	first, n := binary.Uvarint(b)
	if n <= 0 || len(b) <= n || count > formats.ExcelRows || first > formats.ExcelRows {
		return LookupResult{}, errors.New("条件统计位置损坏")
	}
	b = b[n:]
	r := LookupResult{Count: int(count), First: int(first)}
	if countOnly {
		switch b[0] {
		case 'e', 'u', 'n':
			return r, nil
		default:
			return LookupResult{}, errors.New("条件统计值无效")
		}
	}
	switch b[0] {
	case 'e', 'u':
		r.Fault = string(b[1:])
		r.Unknown = b[0] == 'u'
	case 'n':
		if len(b) > 1 {
			if iv, ok := parseInt64Bytes(b[1:]); ok {
				r.Sum = float64(iv)
			} else {
				rat, ok := new(big.Rat).SetString(string(b[1:]))
				if !ok {
					return LookupResult{}, errors.New("条件统计数值损坏")
				}
				r.Sum, _ = rat.Float64()
			}
		}
	default:
		return LookupResult{}, errors.New("条件统计值无效")
	}
	return r, nil
}

// LookupFloat performs the same lookup as Lookup for group and match plans
// while decoding numeric sums directly to float64 without allocating *big.Rat.
func (i *Index) LookupFloat(id int, key []byte, match bool) (LookupResult, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.tx == nil {
		return LookupResult{}, errors.New("条件统计读取已结束")
	}
	if id < 0 || id >= len(i.plans) {
		return LookupResult{}, errors.New("条件统计方案不存在")
	}
	p := &i.plans[id]
	k, v := p.cursor.Seek(key)
	if k == nil || !bytes.Equal(k, key) {
		v = nil
	}
	r, err := decodeFloat(v, p.countOnly)
	if err != nil {
		return LookupResult{}, err
	}
	if p.firstIssue > 0 && (!match || r.First == 0 || p.firstIssue <= r.First) {
		r = LookupResult{Count: p.issue.Count, First: p.issue.First, Fault: p.issue.Fault, Unknown: p.issue.Unknown}
	}
	return r, nil
}

func (i *Index) Lookup(id int, key []byte, match bool) (Result, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.tx == nil {
		return Result{}, errors.New("条件统计读取已结束")
	}
	if id < 0 || id >= len(i.plans) {
		return Result{}, errors.New("条件统计方案不存在")
	}
	p := &i.plans[id]
	k, v := p.cursor.Seek(key)
	if k == nil || !bytes.Equal(k, key) {
		v = nil
	}
	var (
		r   Result
		err error
	)
	if p.countOnly {
		r, err = decodeCountOnly(v)
	} else {
		r, err = decode(v)
	}
	if err != nil {
		return Result{}, err
	}
	if p.firstIssue > 0 && (!match || r.First == 0 || p.firstIssue <= r.First) {
		r = p.issue
	}
	return r, nil
}

func (i *Index) Sum(id, from, to int) (Result, error) {
	var r Result
	err := i.view(id, func(p *indexPlan) error {
		if p.firstIssue > 0 && p.firstIssue <= to {
			if p.firstIssue >= from {
				r = p.issue
				return nil
			}
			k, v := p.issues.Cursor().Seek(rowKey(from))
			if k != nil && bytes.Compare(k, rowKey(to)) <= 0 {
				var err error
				r, err = decode(v)
				return err
			}
		}
		at := func(row int) (*big.Rat, error) {
			cur := p.values.Cursor()
			k, v := cur.Seek(rowKey(row))
			if k == nil {
				_, v = cur.Last()
			} else if !bytes.Equal(k, rowKey(row)) {
				_, v = cur.Prev()
			}
			x, err := decode(v)
			if x.Number == nil {
				x.Number = new(big.Rat)
			}
			return x.Number, err
		}
		lo, err := at(from - 1)
		if err != nil {
			return err
		}
		if p.ordered {
			// Floating-point addition is not associative. For a moving window that
			// needs binary rounding, recover only its occupied terms from the index.
			cur := p.values.Cursor()
			sum := new(big.Rat)
			limit := rowKey(to)
			work := 0
			for k, v := cur.Seek(rowKey(from)); k != nil && bytes.Compare(k, limit) <= 0; k, v = cur.Next() {
				work++
				if work > formats.ConditionalRangeCells {
					return errors.New("滚动求和的精度复核超过单次计算容量")
				}
				next, err := decode(v)
				if err != nil {
					return err
				}
				if next.Number == nil {
					next.Number = new(big.Rat)
				}
				term := new(big.Rat).Sub(next.Number, lo)
				lo = next.Number
				if !excelformula.AddFloat(sum, term) {
					r.Fault = "#NUM!"
					return nil
				}
			}
			r.Number = sum
			return nil
		}
		hi, err := at(to)
		if err != nil {
			return err
		}
		r.Number = hi.Sub(hi, lo)
		return nil
	})
	return r, err
}

// AppendTuple appends the compound key encoding of parts to dst, allowing
// callers to reuse a scratch buffer across viewport lookups.
func AppendTuple(dst []byte, parts []string) []byte {
	if len(parts) == 0 {
		return append(dst, 0)
	}
	for _, s := range parts {
		dst = appendKeyPart(dst, s)
	}
	return dst
}

// Tuple preserves field boundaries for compound keys and empty fields.
func Tuple(parts []string) []byte {
	if len(parts) == 0 {
		return []byte{0}
	}
	total := 0
	for _, s := range parts {
		total += 1 + len(s)
		if len(s) >= 128 {
			total += 4
		}
	}
	return AppendTuple(make([]byte, 0, total), parts)
}
