// Package netdb stores captured network requests in SQLite for fast, durable
// querying. Writes go through a single batching writer so the CDP event path
// never blocks on disk, while reads use a separate WAL connection pool so they
// are not serialised behind writes.
package netdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// Record is one captured request/response pair. A response may be absent
// (failed or cancelled request), so the response fields stay empty.
type Record struct {
	RequestID       string `json:"request_id"`
	SessionID       string `json:"session_id"`
	AppID           string `json:"appid"`
	URL             string `json:"url"`
	Method          string `json:"method"`
	ResourceType    string `json:"type"`
	Status          int    `json:"status"`
	StatusText      string `json:"status_text,omitempty"`
	MimeType        string `json:"mime_type,omitempty"`
	StartedMS       int64  `json:"started_ms"`
	FinishedMS      int64  `json:"finished_ms"`
	DurationMS      int64  `json:"duration_ms"`
	Bytes           int64  `json:"bytes"`
	Failed          bool   `json:"failed"`
	ErrorText       string `json:"error_text,omitempty"`
	PostData        string `json:"post_data,omitempty"`
	RequestHeaders  string `json:"-"`
	ResponseHeaders string `json:"-"`

	// Request body channel.
	ReqBody      []byte `json:"-"`
	ReqKind      string `json:"-"`
	ReqSize      int64  `json:"-"`
	ReqTruncated bool   `json:"-"`
	ReqFile      string `json:"-"`

	// Response body channel.
	Body          []byte `json:"-"`
	BodyKind      string `json:"-"`
	BodySize      int64  `json:"-"`
	BodyTruncated bool   `json:"-"`
	BodyFile      string `json:"-"`

	// Redirect chain index: 0 for the first request of a requestId, 1+ after a
	// 3xx redirect reuses the same id.
	RedirectIndex int `json:"-"`

	// Intercepted marks a request that the fetch tool paused and possibly rewrote.
	Intercepted bool `json:"intercepted,omitempty"`
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS requests (
  request_id       TEXT PRIMARY KEY,
  session_id       TEXT NOT NULL,
  appid            TEXT NOT NULL DEFAULT '',
  url              TEXT NOT NULL,
  method           TEXT,
  resource_type    TEXT,
  status           INTEGER,
  status_text      TEXT,
  mime_type        TEXT,
  started_ms       INTEGER,
  finished_ms      INTEGER,
  duration_ms      INTEGER,
  bytes            INTEGER,
  failed           INTEGER DEFAULT 0,
  error_text       TEXT,
  post_data        TEXT,
  request_headers  TEXT,
  response_headers TEXT,
  body             BLOB,
  req_body         BLOB,
  req_kind         TEXT,
  req_size         INTEGER,
  req_truncated    INTEGER DEFAULT 0,
  req_file         TEXT,
  body_kind        TEXT,
  body_size        INTEGER,
  body_truncated   INTEGER DEFAULT 0,
  body_file        TEXT,
  redirect_index   INTEGER DEFAULT 0,
  intercepted      INTEGER DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_req_started ON requests(session_id, started_ms DESC);
CREATE INDEX IF NOT EXISTS idx_req_appid_started ON requests(appid, started_ms DESC);
CREATE INDEX IF NOT EXISTS idx_req_url     ON requests(session_id, url);
CREATE INDEX IF NOT EXISTS idx_req_status  ON requests(session_id, status);
CREATE INDEX IF NOT EXISTS idx_req_method  ON requests(session_id, method);
CREATE TABLE IF NOT EXISTS ws_frames (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  request_id   TEXT,
  url          TEXT,
  direction    TEXT,
  opcode       INTEGER,
  size         INTEGER,
  payload      BLOB,
  payload_file TEXT DEFAULT '',
  ts_ms        INTEGER
);
CREATE INDEX IF NOT EXISTS idx_ws_req ON ws_frames(request_id, ts_ms);
CREATE INDEX IF NOT EXISTS idx_ws_url ON ws_frames(url, ts_ms);
CREATE TABLE IF NOT EXISTS search_cache (
  cache_key  TEXT PRIMARY KEY,
  source     TEXT,
  keyword    TEXT,
  items      BLOB,
  item_count INTEGER,
  extra      TEXT,
  created_ms INTEGER,
  hits       INTEGER DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_search_cache_created ON search_cache(created_ms);
`

// Store owns two pools over the same file: one for writes, several for reads.
type Store struct {
	write     *sql.DB
	read      *sql.DB
	ch        chan *Record
	flushCh   chan chan struct{}
	done      chan struct{}
	once      sync.Once
	wg        sync.WaitGroup
	bodiesDir string

	dropped atomic.Uint64
	written atomic.Uint64
	wsSeq   atomic.Uint64
}

// Open creates the database and starts the batching writer.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	write, err := openPool(path, 1)
	if err != nil {
		return nil, err
	}
	read, err := openPool(path, 4)
	if err != nil {
		_ = write.Close()
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := write.ExecContext(ctx, schemaSQL); err != nil {
		_ = write.Close()
		_ = read.Close()
		return nil, err
	}
	// Older databases predate the appid column; add it without losing data.
	_, _ = write.ExecContext(ctx, "ALTER TABLE requests ADD COLUMN appid TEXT NOT NULL DEFAULT ''")
	// Body-channel metadata added later; ignore "duplicate column" errors.
	for _, ddl := range []string{
		"ALTER TABLE requests ADD COLUMN req_body BLOB",
		"ALTER TABLE requests ADD COLUMN req_kind TEXT",
		"ALTER TABLE requests ADD COLUMN req_size INTEGER",
		"ALTER TABLE requests ADD COLUMN req_truncated INTEGER DEFAULT 0",
		"ALTER TABLE requests ADD COLUMN req_file TEXT",
		"ALTER TABLE requests ADD COLUMN body_kind TEXT",
		"ALTER TABLE requests ADD COLUMN body_size INTEGER",
		"ALTER TABLE requests ADD COLUMN body_truncated INTEGER DEFAULT 0",
		"ALTER TABLE requests ADD COLUMN body_file TEXT",
		"ALTER TABLE requests ADD COLUMN redirect_index INTEGER DEFAULT 0",
		"ALTER TABLE requests ADD COLUMN intercepted INTEGER DEFAULT 0",
		"ALTER TABLE ws_frames ADD COLUMN payload_file TEXT DEFAULT ''",
	} {
		_, _ = write.ExecContext(ctx, ddl)
	}
	bodiesDir := filepath.Join(filepath.Dir(path), "bodies")
	_ = os.MkdirAll(bodiesDir, 0o755)
	s := &Store{write: write, read: read, ch: make(chan *Record, 4096),
		flushCh: make(chan chan struct{}, 1), done: make(chan struct{}), bodiesDir: bodiesDir}
	s.wg.Add(1)
	go s.loop()
	return s, nil
}

func openPool(path string, maxConns int) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pragmas := []string{
		"PRAGMA busy_timeout=5000",
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA cache_size=-32000",
		"PRAGMA temp_store=MEMORY",
		"PRAGMA mmap_size=268435456",
	}
	for _, p := range pragmas {
		if _, err := db.ExecContext(ctx, p); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return db, nil
}

// Enqueue never blocks: when the buffer is full the record is dropped and
// counted, which keeps the CDP event path responsive under bursty traffic.
func (s *Store) Enqueue(r *Record) {
	if r == nil || r.RequestID == "" {
		return
	}
	select {
	case s.ch <- r:
	default:
		s.dropped.Add(1)
	}
}

func (s *Store) Dropped() uint64 { return s.dropped.Load() }
func (s *Store) Written() uint64 { return s.written.Load() }

// loop merges events for the same request and flushes in batches.
func (s *Store) loop() {
	defer s.wg.Done()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	pending := map[string]*Record{}
	flush := func() {
		if len(pending) == 0 {
			return
		}
		s.flush(pending)
		pending = map[string]*Record{}
	}
	for {
		select {
		case r := <-s.ch:
			merge(pending, r)
			if len(pending) >= 200 {
				flush()
			}
		case <-ticker.C:
			flush()
		case ack := <-s.flushCh:
			// Drain anything still queued so the caller sees its own writes.
			drained := false
			for !drained {
				select {
				case r := <-s.ch:
					merge(pending, r)
				default:
					drained = true
				}
			}
			flush()
			close(ack)
		case <-s.done:
			for {
				select {
				case r := <-s.ch:
					merge(pending, r)
				default:
					flush()
					return
				}
			}
		}
	}
}

// merge keeps the most complete view of a request within one batch.
func merge(pending map[string]*Record, r *Record) {
	existing, ok := pending[r.RequestID]
	if !ok {
		copy := *r
		pending[r.RequestID] = &copy
		return
	}
	if r.URL != "" {
		existing.URL = r.URL
	}
	if r.Method != "" {
		existing.Method = r.Method
	}
	if r.ResourceType != "" {
		existing.ResourceType = r.ResourceType
	}
	if r.Status != 0 {
		existing.Status = r.Status
	}
	if r.StatusText != "" {
		existing.StatusText = r.StatusText
	}
	if r.MimeType != "" {
		existing.MimeType = r.MimeType
	}
	if r.StartedMS != 0 {
		existing.StartedMS = r.StartedMS
	}
	if r.FinishedMS != 0 {
		existing.FinishedMS = r.FinishedMS
	}
	if r.Bytes != 0 {
		existing.Bytes = r.Bytes
	}
	if r.Failed {
		existing.Failed = true
	}
	if r.ErrorText != "" {
		existing.ErrorText = r.ErrorText
	}
	if r.PostData != "" {
		existing.PostData = r.PostData
	}
	if r.RequestHeaders != "" {
		existing.RequestHeaders = r.RequestHeaders
	}
	if r.ResponseHeaders != "" {
		existing.ResponseHeaders = r.ResponseHeaders
	}
	if len(r.ReqBody) > 0 {
		existing.ReqBody = r.ReqBody
	}
	if r.ReqKind != "" {
		existing.ReqKind = r.ReqKind
	}
	if r.ReqSize > 0 {
		existing.ReqSize = r.ReqSize
	}
	if r.ReqTruncated {
		existing.ReqTruncated = true
	}
	if r.ReqFile != "" {
		existing.ReqFile = r.ReqFile
	}
	if len(r.Body) > 0 {
		existing.Body = r.Body
	}
	if r.BodyKind != "" {
		existing.BodyKind = r.BodyKind
	}
	if r.BodySize > 0 {
		existing.BodySize = r.BodySize
	}
	if r.BodyTruncated {
		existing.BodyTruncated = true
	}
	if r.BodyFile != "" {
		existing.BodyFile = r.BodyFile
	}
	if r.RedirectIndex > existing.RedirectIndex {
		existing.RedirectIndex = r.RedirectIndex
	}
	if r.Intercepted {
		existing.Intercepted = true
	}
	existing.DurationMS = existing.FinishedMS - existing.StartedMS
	if existing.DurationMS < 0 {
		existing.DurationMS = 0
	}
}

// preparedBody is the result of deciding inline-vs-file for one payload.
type preparedBody struct {
	blob      []byte
	file      string
	size      int64
	truncated bool
}

func (s *Store) flush(pending map[string]*Record) {
	// Externalise large payloads BEFORE opening the transaction: writing a
	// multi-megabyte file while holding the write lock would stall every other
	// queued record. Oversized PostData is routed through the same req_file
	// path so SQLite never stores giant text columns inline either.
	prepared := make(map[string][2]preparedBody, len(pending))
	postDataOut := make(map[string]string, len(pending))
	for id, r := range pending {
		reqRaw := r.ReqBody
		pd := r.PostData
		if len(pd) > MaxInlineBody {
			if len(reqRaw) == 0 {
				reqRaw = []byte(pd)
			}
			pd = ""
		}
		postDataOut[id] = pd
		reqPB := prepareBodyValue(r.RequestID, "req", reqRaw, r.ReqTruncated, s.bodiesDir)
		if reqPB.file == "" && len(reqPB.blob) == 0 && r.ReqFile != "" {
			reqPB.file = r.ReqFile
			reqPB.size = r.ReqSize
		}
		respPB := prepareBodyValue(r.RequestID, "resp", r.Body, r.BodyTruncated, s.bodiesDir)
		if respPB.file == "" && len(respPB.blob) == 0 && r.BodyFile != "" {
			respPB.file = r.BodyFile
			respPB.size = r.BodySize
		}
		prepared[id] = [2]preparedBody{reqPB, respPB}
	}
	tx, err := s.write.Begin()
	if err != nil {
		s.dropped.Add(uint64(len(pending)))
		return
	}
	stmt, err := tx.Prepare(`INSERT INTO requests(
		request_id, session_id, appid, url, method, resource_type, status, status_text,
		mime_type, started_ms, finished_ms, duration_ms, bytes, failed, error_text,
		post_data, request_headers, response_headers, body,
		req_body, req_kind, req_size, req_truncated, req_file,
		body_kind, body_size, body_truncated, body_file, redirect_index, intercepted
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(request_id) DO UPDATE SET
		appid=CASE WHEN excluded.appid <> '' THEN excluded.appid ELSE requests.appid END,
		url=CASE WHEN excluded.url <> '' THEN excluded.url ELSE requests.url END,
		method=CASE WHEN excluded.method <> '' THEN excluded.method ELSE requests.method END,
		resource_type=CASE WHEN excluded.resource_type <> '' THEN excluded.resource_type ELSE requests.resource_type END,
		status=CASE WHEN excluded.status <> 0 THEN excluded.status ELSE requests.status END,
		status_text=CASE WHEN excluded.status_text <> '' THEN excluded.status_text ELSE requests.status_text END,
		mime_type=CASE WHEN excluded.mime_type <> '' THEN excluded.mime_type ELSE requests.mime_type END,
		started_ms=CASE WHEN excluded.started_ms <> 0 THEN excluded.started_ms ELSE requests.started_ms END,
		finished_ms=CASE WHEN excluded.finished_ms <> 0 THEN excluded.finished_ms ELSE requests.finished_ms END,
		duration_ms=CASE WHEN excluded.duration_ms <> 0 THEN excluded.duration_ms ELSE requests.duration_ms END,
		bytes=CASE WHEN excluded.bytes <> 0 THEN excluded.bytes ELSE requests.bytes END,
		failed=MAX(requests.failed, excluded.failed),
		error_text=CASE WHEN excluded.error_text <> '' THEN excluded.error_text ELSE requests.error_text END,
		post_data=CASE WHEN excluded.post_data <> '' THEN excluded.post_data WHEN excluded.req_file <> '' THEN '' ELSE requests.post_data END,
		request_headers=CASE WHEN excluded.request_headers <> '' THEN excluded.request_headers ELSE requests.request_headers END,
		response_headers=CASE WHEN excluded.response_headers <> '' THEN excluded.response_headers ELSE requests.response_headers END,
		body=CASE WHEN excluded.body IS NOT NULL OR excluded.body_file <> '' THEN excluded.body ELSE requests.body END,
		req_body=CASE WHEN excluded.req_body IS NOT NULL OR excluded.req_file <> '' THEN excluded.req_body ELSE requests.req_body END,
		req_kind=CASE WHEN excluded.req_kind <> '' THEN excluded.req_kind ELSE requests.req_kind END,
		req_size=CASE WHEN excluded.req_size <> 0 THEN excluded.req_size ELSE requests.req_size END,
		req_truncated=CASE WHEN excluded.req_body IS NOT NULL OR excluded.req_file <> '' THEN excluded.req_truncated ELSE requests.req_truncated END,
		req_file=CASE WHEN excluded.req_body IS NOT NULL OR excluded.req_file <> '' THEN excluded.req_file ELSE requests.req_file END,
		body_kind=CASE WHEN excluded.body_kind <> '' THEN excluded.body_kind ELSE requests.body_kind END,
		body_size=CASE WHEN excluded.body_size <> 0 THEN excluded.body_size ELSE requests.body_size END,
		body_truncated=CASE WHEN excluded.body IS NOT NULL OR excluded.body_file <> '' THEN excluded.body_truncated ELSE requests.body_truncated END,
		body_file=CASE WHEN excluded.body IS NOT NULL OR excluded.body_file <> '' THEN excluded.body_file ELSE requests.body_file END,
		redirect_index=MAX(requests.redirect_index, excluded.redirect_index),
		intercepted=MAX(requests.intercepted, excluded.intercepted)`)
	if err != nil {
		_ = tx.Rollback()
		s.dropped.Add(uint64(len(pending)))
		return
	}
	count := 0
	for _, r := range pending {
		pb := prepared[r.RequestID]
		reqBlob, reqFile, reqSize, reqTrunc := pb[0].blob, pb[0].file, pb[0].size, pb[0].truncated
		respBlob, respFile, respSize, respTrunc := pb[1].blob, pb[1].file, pb[1].size, pb[1].truncated
		if _, err := stmt.Exec(
			r.RequestID, r.SessionID, r.AppID, r.URL, r.Method, r.ResourceType, r.Status, r.StatusText,
			r.MimeType, r.StartedMS, r.FinishedMS, r.DurationMS, r.Bytes, boolInt(r.Failed),
			r.ErrorText, postDataOut[r.RequestID], r.RequestHeaders, r.ResponseHeaders, respBlob,
			reqBlob, r.ReqKind, reqSize, boolInt(reqTrunc), reqFile,
			r.BodyKind, respSize, boolInt(respTrunc), respFile, r.RedirectIndex, boolInt(r.Intercepted),
		); err != nil {
			continue
		}
		count++
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		s.dropped.Add(uint64(count))
		return
	}
	s.written.Add(uint64(count))
}

// prepareBodyValue decides between an inline BLOB and an external file using
// MaxInlineBody for both text and binary payloads.
func prepareBodyValue(id, side string, data []byte, truncated bool, bodiesDir string) preparedBody {
	if len(data) == 0 {
		return preparedBody{truncated: truncated}
	}
	size := int64(len(data))
	if len(data) <= MaxInlineBody {
		return preparedBody{blob: data, size: size, truncated: truncated}
	}
	if bodiesDir == "" {
		return preparedBody{blob: data[:MaxInlineBody], size: size, truncated: true}
	}
	path := filepath.Join(bodiesDir, safeBodyFilename(id, side))
	if err := writeFileAtomic(path, data); err != nil {
		return preparedBody{blob: data[:MaxInlineBody], size: size, truncated: true}
	}
	return preparedBody{file: path, size: size, truncated: truncated}
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// readBody resolves the full body, loading the external file when present.
func (s *Store) readBody(blob []byte, file string) []byte {
	if file != "" {
		if data, err := os.ReadFile(file); err == nil {
			return data
		}
	}
	return blob
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// Flush synchronously drains queued records to disk. It waits for the writer
// to acknowledge, so a caller can read back its own writes immediately.
func (s *Store) Flush(timeout time.Duration) {
	select {
	case <-s.done:
		return
	default:
	}
	ack := make(chan struct{})
	select {
	case s.flushCh <- ack:
	case <-time.After(timeout):
		return
	}
	select {
	case <-ack:
	case <-time.After(timeout):
	}
}

func (s *Store) Close() error {
	var err error
	s.once.Do(func() {
		close(s.done)
		s.wg.Wait()
		if s.write != nil {
			err = s.write.Close()
		}
		if s.read != nil {
			if e := s.read.Close(); err == nil {
				err = e
			}
		}
	})
	return err
}

// Query describes a list request.
type Query struct {
	SessionID      string
	AppID          string
	URLRegex       string
	URLContains    string
	Method         string
	Type           string
	BodyKind       string
	ExternalOnly   bool
	MinSize        int64
	StatusMin      int
	OnlyFailed     bool
	SinceMS        int64
	UntilMS        int64
	HeaderContains string
	Intercepted    bool
	SortBy         string
	Desc           bool
	Offset         int
	Limit          int
}

// List returns a page of records plus the total matching count.
func (s *Store) List(ctx context.Context, q Query) ([]Record, int, error) {
	where := []string{"1=1"}
	args := []any{}
	if q.SessionID != "" {
		where = append(where, "session_id = ?")
		args = append(args, q.SessionID)
	}
	if q.AppID != "" {
		where = append(where, "appid = ?")
		args = append(args, q.AppID)
	}
	if q.URLContains != "" {
		where = append(where, "url LIKE ?")
		args = append(args, "%"+q.URLContains+"%")
	}
	if q.Method != "" {
		where = append(where, "method = ?")
		args = append(args, strings.ToUpper(q.Method))
	}
	if q.Type != "" {
		where = append(where, "LOWER(resource_type) = LOWER(?)")
		args = append(args, q.Type)
	}
	if q.BodyKind != "" {
		where = append(where, "(body_kind = ? OR req_kind = ?)")
		args = append(args, strings.ToLower(q.BodyKind), strings.ToLower(q.BodyKind))
	}
	if q.ExternalOnly {
		where = append(where, "(body_file <> '' OR req_file <> '')")
	}
	if q.MinSize > 0 {
		where = append(where, "(CASE WHEN body_size > 0 THEN body_size ELSE bytes END) >= ?")
		args = append(args, q.MinSize)
	}
	if q.StatusMin > 0 {
		where = append(where, "status >= ?")
		args = append(args, q.StatusMin)
	}
	if q.OnlyFailed {
		where = append(where, "failed = 1")
	}
	if q.SinceMS > 0 {
		where = append(where, "started_ms >= ?")
		args = append(args, q.SinceMS)
	}
	if q.UntilMS > 0 {
		where = append(where, "started_ms <= ?")
		args = append(args, q.UntilMS)
	}
	if q.HeaderContains != "" {
		where = append(where, "request_headers LIKE ?")
		args = append(args, "%"+q.HeaderContains+"%")
	}
	if q.Intercepted {
		where = append(where, "intercepted = 1")
	}
	clause := strings.Join(where, " AND ")
	order := orderClause(q.SortBy, q.Desc)

	// Regex filtering cannot be evaluated in SQLite; scan matching summary rows
	// first so total and offset/limit pagination stay accurate.
	if q.URLRegex != "" {
		re, err := regexp.Compile(q.URLRegex)
		if err != nil {
			return nil, 0, err
		}
		rows, err := s.read.QueryContext(ctx,
			"SELECT "+summaryColumns+" FROM requests WHERE "+clause+" "+order, args...)
		if err != nil {
			return nil, 0, err
		}
		defer rows.Close()
		all, err := scanSummary(rows)
		if err != nil {
			return nil, 0, err
		}
		matched := make([]Record, 0, len(all))
		for _, r := range all {
			if re.MatchString(r.URL) {
				matched = append(matched, r)
			}
		}
		total := len(matched)
		start := q.Offset
		if start < 0 {
			start = 0
		}
		if start >= total {
			return []Record{}, total, nil
		}
		end := total
		if q.Limit > 0 && start+q.Limit < end {
			end = start + q.Limit
		}
		return matched[start:end], total, nil
	}

	var total int
	if err := s.read.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM requests WHERE "+clause, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	query := "SELECT " + summaryColumns + " FROM requests WHERE " + clause + " " + order + " LIMIT ? OFFSET ?"
	args = append(args, q.Limit, q.Offset)
	rows, err := s.read.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out, err := scanSummary(rows)
	if err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

func orderClause(sortBy string, desc bool) string {
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	switch strings.ToLower(sortBy) {
	case "size":
		return "ORDER BY bytes " + dir
	case "status":
		return "ORDER BY status " + dir
	case "duration":
		return "ORDER BY duration_ms " + dir
	case "url":
		return "ORDER BY url " + dir
	default:
		return "ORDER BY started_ms " + dir
	}
}

const columns = `request_id, session_id, appid, url, method, resource_type, status, status_text,
	mime_type, started_ms, finished_ms, duration_ms, bytes, failed, error_text,
	post_data, request_headers, response_headers, body,
	req_body, req_kind, req_size, req_truncated, req_file,
	body_kind, body_size, body_truncated, body_file, redirect_index, intercepted`

func scanRecords(rows *sql.Rows) ([]Record, error) {
	out := []Record{}
	for rows.Next() {
		var r Record
		var failed, reqTrunc, bodyTrunc, intercepted int
		var body, reqBody []byte
		if err := rows.Scan(&r.RequestID, &r.SessionID, &r.AppID, &r.URL, &r.Method, &r.ResourceType,
			&r.Status, &r.StatusText, &r.MimeType, &r.StartedMS, &r.FinishedMS, &r.DurationMS,
			&r.Bytes, &failed, &r.ErrorText, &r.PostData, &r.RequestHeaders,
			&r.ResponseHeaders, &body,
			&reqBody, &r.ReqKind, &r.ReqSize, &reqTrunc, &r.ReqFile,
			&r.BodyKind, &r.BodySize, &bodyTrunc, &r.BodyFile, &r.RedirectIndex, &intercepted); err != nil {
			return nil, err
		}
		r.Failed = failed != 0
		r.ReqTruncated = reqTrunc != 0
		r.BodyTruncated = bodyTrunc != 0
		r.Intercepted = intercepted != 0
		r.Body = body
		r.ReqBody = reqBody
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetMeta returns one record by id with inline payloads only, keeping external
// body files on disk so callers can read head/tail or byte ranges without
// loading multi-megabyte payloads into memory.
func (s *Store) GetMeta(ctx context.Context, id string) (*Record, error) {
	row := s.read.QueryRowContext(ctx, "SELECT "+columns+" FROM requests WHERE request_id = ?", id)
	var r Record
	var failed, reqTrunc, bodyTrunc, intercepted int
	var body, reqBody []byte
	if err := row.Scan(&r.RequestID, &r.SessionID, &r.AppID, &r.URL, &r.Method, &r.ResourceType,
		&r.Status, &r.StatusText, &r.MimeType, &r.StartedMS, &r.FinishedMS, &r.DurationMS,
		&r.Bytes, &failed, &r.ErrorText, &r.PostData, &r.RequestHeaders,
		&r.ResponseHeaders, &body,
		&reqBody, &r.ReqKind, &r.ReqSize, &reqTrunc, &r.ReqFile,
		&r.BodyKind, &r.BodySize, &bodyTrunc, &r.BodyFile, &r.RedirectIndex, &intercepted); err != nil {
		return nil, err
	}
	r.Failed = failed != 0
	r.ReqTruncated = reqTrunc != 0
	r.BodyTruncated = bodyTrunc != 0
	r.Intercepted = intercepted != 0
	r.Body = body
	r.ReqBody = reqBody
	if r.BodySize == 0 && len(r.Body) > 0 {
		r.BodySize = int64(len(r.Body))
	}
	if r.ReqSize == 0 && len(r.ReqBody) > 0 {
		r.ReqSize = int64(len(r.ReqBody))
	}
	return &r, nil
}

// Get returns one record by id, transparently resolving external body files.
func (s *Store) Get(ctx context.Context, id string) (*Record, error) {
	r, err := s.GetMeta(ctx, id)
	if err != nil {
		return nil, err
	}
	r.Body = s.readBody(r.Body, r.BodyFile)
	r.ReqBody = s.readBody(r.ReqBody, r.ReqFile)
	if r.BodySize == 0 && len(r.Body) > 0 {
		r.BodySize = int64(len(r.Body))
	}
	if r.ReqSize == 0 && len(r.ReqBody) > 0 {
		r.ReqSize = int64(len(r.ReqBody))
	}
	return r, nil
}

// Search matches a pattern in the URL, request body or response body.
// When scope only touches SQLite columns (url, or request/response with no
// externalised files on disk) non-regex searches run directly in SQLite.
// Otherwise candidates are scanned in newest-first order with streaming 64KB
// chunk reads over external body files so oversized responses and requests
// remain fully searchable without loading whole files into memory.
func (s *Store) Search(ctx context.Context, session, appid, pattern, scope string, useRegex bool, limit int) ([]Record, error) {
	base := []string{"1=1"}
	args := []any{}
	if session != "" {
		base = append(base, "session_id = ?")
		args = append(args, session)
	}
	if appid != "" {
		base = append(base, "appid = ?")
		args = append(args, appid)
	}
	if limit < 1 {
		limit = 20
	}

	// Split "a AND b" / "a OR b" into terms. A bare pattern is a single term.
	terms, op, err := ParsePattern(pattern)
	if err != nil {
		return nil, err
	}
	joiner := " AND "
	if op == "or" {
		joiner = " OR "
	}

	hasExternal := false
	if scope != "url" {
		extCond := "body_file <> ''"
		if scope == "request" {
			extCond = "req_file <> ''"
		} else if scope == "all" {
			extCond = "(body_file <> '' OR req_file <> '')"
		}
		var cnt int
		if err := s.read.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM requests WHERE "+strings.Join(base, " AND ")+" AND "+extCond, args...).Scan(&cnt); err == nil && cnt > 0 {
			hasExternal = true
		}
	}

	if !useRegex && !hasExternal {
		conds := make([]string, 0, len(terms))
		for _, term := range terms {
			like := "%" + term.Text + "%"
			likeOp := "LIKE"
			if term.Negate {
				likeOp = "NOT LIKE"
			}
			switch scope {
			case "request":
				if term.Negate {
					conds = append(conds, "NOT (COALESCE(post_data,'') LIKE ? OR COALESCE(CAST(req_body AS TEXT),'') LIKE ?)")
				} else {
					conds = append(conds, "(COALESCE(post_data,'') LIKE ? OR COALESCE(CAST(req_body AS TEXT),'') LIKE ?)")
				}
				args = append(args, like, like)
			case "response":
				conds = append(conds, "COALESCE(CAST(body AS TEXT),'') "+likeOp+" ?")
				args = append(args, like)
			case "all":
				if term.Negate {
					conds = append(conds, "NOT (url LIKE ? OR COALESCE(post_data,'') LIKE ? OR COALESCE(CAST(req_body AS TEXT),'') LIKE ? OR COALESCE(CAST(body AS TEXT),'') LIKE ?)")
				} else {
					conds = append(conds, "(url LIKE ? OR COALESCE(post_data,'') LIKE ? OR COALESCE(CAST(req_body AS TEXT),'') LIKE ? OR COALESCE(CAST(body AS TEXT),'') LIKE ?)")
				}
				args = append(args, like, like, like, like)
			default: // url
				conds = append(conds, "url "+likeOp+" ?")
				args = append(args, like)
			}
		}
		base = append(base, "("+strings.Join(conds, joiner)+")")
		query := "SELECT " + summaryColumns + " FROM requests WHERE " +
			strings.Join(base, " AND ") + " ORDER BY started_ms DESC LIMIT ?"
		args = append(args, limit)
		rows, err := s.read.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		return scanSummary(rows)
	}

	var compiled []*regexp.Regexp
	if useRegex {
		compiled = make([]*regexp.Regexp, 0, len(terms))
		for _, term := range terms {
			re, err := regexp.Compile(term.Text)
			if err != nil {
				return nil, err
			}
			compiled = append(compiled, re)
		}
	}

	rows, err := s.read.QueryContext(ctx,
		`SELECT request_id, url, COALESCE(post_data,''), req_body, COALESCE(req_kind,''), COALESCE(req_file,''),
		        body, COALESCE(body_kind,''), COALESCE(body_file,''), COALESCE(mime_type,'')
		 FROM requests WHERE `+strings.Join(base, " AND ")+` ORDER BY started_ms DESC LIMIT 2000`, args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id, urlStr, postData, reqKind, reqFile, bodyKind, bodyFile, mimeType string
		var reqBody, respBody []byte
		if err := rows.Scan(&id, &urlStr, &postData, &reqBody, &reqKind, &reqFile, &respBody, &bodyKind, &bodyFile, &mimeType); err != nil {
			continue
		}
		hits := make([]bool, len(terms))
		switch scope {
		case "request":
			matchTermsInBytes([]byte(postData), terms, compiled, useRegex, hits)
			matchTermsInBytes(reqBody, terms, compiled, useRegex, hits)
			if reqFile != "" && !isSkipSearchMedia(reqKind, "") {
				matchTermsInFile(reqFile, terms, compiled, useRegex, hits)
			}
		case "response":
			matchTermsInBytes(respBody, terms, compiled, useRegex, hits)
			if bodyFile != "" && !isSkipSearchMedia(bodyKind, mimeType) {
				matchTermsInFile(bodyFile, terms, compiled, useRegex, hits)
			}
		case "all":
			matchTermsInBytes([]byte(urlStr), terms, compiled, useRegex, hits)
			matchTermsInBytes([]byte(postData), terms, compiled, useRegex, hits)
			matchTermsInBytes(reqBody, terms, compiled, useRegex, hits)
			matchTermsInBytes(respBody, terms, compiled, useRegex, hits)
			if reqFile != "" && !isSkipSearchMedia(reqKind, "") {
				matchTermsInFile(reqFile, terms, compiled, useRegex, hits)
			}
			if bodyFile != "" && !isSkipSearchMedia(bodyKind, mimeType) {
				matchTermsInFile(bodyFile, terms, compiled, useRegex, hits)
			}
		default: // url
			matchTermsInBytes([]byte(urlStr), terms, compiled, useRegex, hits)
		}
		if evalTermHits(terms, hits, op) {
			ids = append(ids, id)
			if len(ids) >= limit {
				break
			}
		}
	}
	rows.Close()
	if len(ids) == 0 {
		return []Record{}, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	idArgs := make([]any, len(ids))
	for i, id := range ids {
		idArgs[i] = id
	}
	res, err := s.read.QueryContext(ctx,
		"SELECT "+summaryColumns+" FROM requests WHERE request_id IN ("+placeholders+") ORDER BY started_ms DESC", idArgs...)
	if err != nil {
		return nil, err
	}
	defer res.Close()
	return scanSummary(res)
}

// summaryColumns excludes BLOB payloads so list/search never copy large data,
// while exposing compact size/kind/file metadata for externalised bodies.
const summaryColumns = `request_id, session_id, appid, url, method, resource_type, status,
	status_text, mime_type, started_ms, finished_ms, duration_ms, bytes, failed, error_text,
	COALESCE(req_kind,''), COALESCE(req_size,0), COALESCE(req_file,''),
	COALESCE(body_kind,''), COALESCE(body_size,0), COALESCE(body_file,''), intercepted`

func scanSummary(rows *sql.Rows) ([]Record, error) {
	out := []Record{}
	for rows.Next() {
		var r Record
		var failed, intercepted int
		if err := rows.Scan(&r.RequestID, &r.SessionID, &r.AppID, &r.URL, &r.Method,
			&r.ResourceType, &r.Status, &r.StatusText, &r.MimeType, &r.StartedMS,
			&r.FinishedMS, &r.DurationMS, &r.Bytes, &failed, &r.ErrorText,
			&r.ReqKind, &r.ReqSize, &r.ReqFile,
			&r.BodyKind, &r.BodySize, &r.BodyFile, &intercepted); err != nil {
			return nil, err
		}
		r.Failed = failed != 0
		r.Intercepted = intercepted != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// Term is one search word, optionally negated.
type Term struct {
	Text   string
	Negate bool
}

const (
	maxTerms    = 10
	maxTermSize = 256
)

// ParsePattern splits a search string into terms joined by && or ||.
// "a && b" requires both, "a || b" requires either, "!a" / "NOT a" excludes.
// Uppercase AND/OR are accepted as aliases. Lowercase words are never split,
// so searching "sand" stays one term. Mixed expressions are OR groups of AND:
// "a && b || c" becomes ["a","b"] with op "or".
func ParsePattern(pattern string) ([]Term, string, error) {
	trimmed := strings.TrimSpace(pattern)
	if trimmed == "" {
		return nil, "", errors.New("pattern 不能为空")
	}
	if len(trimmed) > 2048 {
		return nil, "", errors.New("pattern 过长（上限 2048 字符）")
	}
	trimmed = trimOuterParens(trimmed)

	op := "and"
	sep := ""
	switch {
	case strings.Contains(trimmed, " || "):
		op, sep = "or", " || "
	case strings.Contains(trimmed, " OR "):
		op, sep = "or", " OR "
	case strings.Contains(trimmed, " && "):
		sep = " && "
	case strings.Contains(trimmed, " AND "):
		sep = " AND "
	}

	var parts []string
	if sep != "" {
		parts = splitTopLevel(trimmed, sep)
	} else {
		parts = []string{trimmed}
	}

	terms := make([]Term, 0, len(parts))
	for _, raw := range parts {
		text := trimOuterParens(raw)
		if text == "" {
			continue
		}
		negate := false
		if strings.HasPrefix(text, "!") {
			negate = true
			text = strings.TrimSpace(text[1:])
		} else if strings.HasPrefix(text, "NOT ") {
			negate = true
			text = strings.TrimSpace(text[4:])
		}
		if text == "" {
			continue
		}
		if len(text) > maxTermSize {
			return nil, "", errors.New("搜索词过长（上限 256 字符）")
		}
		terms = append(terms, Term{Text: text, Negate: negate})
	}
	if len(terms) == 0 {
		return nil, "", errors.New("pattern 没有有效搜索词")
	}
	if len(terms) > maxTerms {
		return nil, "", errors.New("搜索词过多（上限 10 个）")
	}
	return terms, op, nil
}

// trimOuterParens strips only balanced wrapping parentheses such as "(a && b)",
// leaving regex groups like "foo_(bar|baz)" intact.
func trimOuterParens(s string) string {
	s = strings.TrimSpace(s)
	for len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		depth := 0
		wraps := true
		for i := 0; i < len(s); i++ {
			if s[i] == '(' {
				depth++
			} else if s[i] == ')' {
				depth--
				if depth == 0 && i < len(s)-1 {
					wraps = false
					break
				}
			}
		}
		if !wraps || depth != 0 {
			break
		}
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

// splitTopLevel splits on sep while ignoring separators inside quotes.
func splitTopLevel(text, sep string) []string {
	var out []string
	var cur strings.Builder
	inQuote := rune(0)
	for i := 0; i < len(text); i++ {
		ch := rune(text[i])
		if inQuote != 0 {
			cur.WriteByte(text[i])
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			inQuote = ch
			cur.WriteByte(text[i])
			continue
		}
		if strings.HasPrefix(text[i:], sep) {
			out = append(out, cur.String())
			cur.Reset()
			i += len(sep) - 1
			continue
		}
		cur.WriteByte(text[i])
	}
	out = append(out, cur.String())
	return out
}

// MarkIntercepted flags a request as paused by the fetch tool. When the record
// does not exist yet it inserts a minimal row so the interception is visible.
func (s *Store) MarkIntercepted(ctx context.Context, rec *Record) error {
	if rec == nil || rec.RequestID == "" {
		return nil
	}
	res, err := s.write.ExecContext(ctx,
		"UPDATE requests SET intercepted = 1 WHERE request_id = ?", rec.RequestID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = s.write.ExecContext(ctx,
		`INSERT INTO requests(request_id, session_id, appid, url, method, started_ms, intercepted)
		 VALUES(?,?,?,?,?,?,1)`,
		rec.RequestID, rec.SessionID, rec.AppID, rec.URL, rec.Method, rec.StartedMS)
	return err
}

// WSFrame is one WebSocket message in either direction.
type WSFrame struct {
	RequestID   string `json:"request_id"`
	URL         string `json:"url"`
	Direction   string `json:"direction"` // sent | received
	Opcode      int    `json:"opcode"`
	Size        int    `json:"size"`
	Payload     []byte `json:"-"`
	PayloadFile string `json:"-"`
	TSMS        int64  `json:"ts_ms"`
}

// AddWSFrame appends a WebSocket frame, externalising oversized payloads to
// bodiesDir so SQLite stays compact without truncating data.
func (s *Store) AddWSFrame(ctx context.Context, f WSFrame) error {
	f.Size = len(f.Payload)
	var blob []byte
	var file string
	if len(f.Payload) <= MaxInlineBody {
		blob = f.Payload
	} else {
		key := fmt.Sprintf("ws-%s-%d-%d", f.RequestID, f.TSMS, s.wsSeq.Add(1))
		pb := prepareBodyValue(key, "ws", f.Payload, false, s.bodiesDir)
		blob = pb.blob
		file = pb.file
	}
	_, err := s.write.ExecContext(ctx,
		`INSERT INTO ws_frames(request_id, url, direction, opcode, size, payload, payload_file, ts_ms)
		 VALUES(?,?,?,?,?,?,?,?)`,
		f.RequestID, f.URL, f.Direction, f.Opcode, f.Size, blob, file, f.TSMS)
	return err
}

// ListWSFrames returns the newest frames for a request or URL.
func (s *Store) ListWSFrames(ctx context.Context, requestID, url string, limit int, includePayload bool) ([]WSFrame, error) {
	where := []string{"1=1"}
	args := []any{}
	if requestID != "" {
		where = append(where, "request_id = ?")
		args = append(args, requestID)
	}
	if url != "" {
		where = append(where, "url LIKE ?")
		args = append(args, "%"+url+"%")
	}
	if limit < 1 || limit > 500 {
		limit = 100
	}
	cols := "request_id, url, direction, opcode, size, COALESCE(payload_file,''), ts_ms"
	if includePayload {
		cols = "request_id, url, direction, opcode, size, payload, COALESCE(payload_file,''), ts_ms"
	}
	query := "SELECT " + cols + " FROM ws_frames WHERE " + strings.Join(where, " AND ") +
		" ORDER BY ts_ms DESC, id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.read.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WSFrame{}
	for rows.Next() {
		var f WSFrame
		if includePayload {
			var payload []byte
			if err := rows.Scan(&f.RequestID, &f.URL, &f.Direction, &f.Opcode, &f.Size, &payload, &f.PayloadFile, &f.TSMS); err != nil {
				return nil, err
			}
			f.Payload = payload
		} else if err := rows.Scan(&f.RequestID, &f.URL, &f.Direction, &f.Opcode, &f.Size, &f.PayloadFile, &f.TSMS); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// CleanupWSFrames trims frames older than the cutoff and reclaims orphan files.
func (s *Store) CleanupWSFrames(ctx context.Context, olderThan time.Time) error {
	res, err := s.write.ExecContext(ctx, "DELETE FROM ws_frames WHERE ts_ms < ?", olderThan.UnixMilli())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.removeOrphanBodies(ctx)
	}
	return nil
}

// SearchCacheEntry is one cached keyword result for an online search source.
type SearchCacheEntry struct {
	Key       string
	Source    string
	Keyword   string
	Items     []byte // JSON array
	ItemCount int
	Extra     []byte // JSON object (note, cache_seconds)
	CreatedMS int64
	Hits      int64
}

// GetSearchCache returns a cached search younger than maxAge, bumping its hit
// counter. A missing or expired entry returns (nil, nil).
func (s *Store) GetSearchCache(ctx context.Context, key string, maxAge time.Duration) (*SearchCacheEntry, error) {
	cutoff := time.Now().Add(-maxAge).UnixMilli()
	entry := &SearchCacheEntry{}
	err := s.read.QueryRowContext(ctx,
		`SELECT cache_key, source, keyword, items, item_count, extra, created_ms, hits
		 FROM search_cache WHERE cache_key = ? AND created_ms >= ?`, key, cutoff,
	).Scan(&entry.Key, &entry.Source, &entry.Keyword, &entry.Items,
		&entry.ItemCount, &entry.Extra, &entry.CreatedMS, &entry.Hits)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	_, _ = s.write.ExecContext(ctx,
		"UPDATE search_cache SET hits = hits + 1 WHERE cache_key = ?", key)
	return entry, nil
}

// PutSearchCache stores or replaces a cached search result.
func (s *Store) PutSearchCache(ctx context.Context, entry SearchCacheEntry) error {
	_, err := s.write.ExecContext(ctx,
		`INSERT INTO search_cache(cache_key, source, keyword, items, item_count, extra, created_ms, hits)
		 VALUES(?,?,?,?,?,?,?,0)
		 ON CONFLICT(cache_key) DO UPDATE SET
		   source=excluded.source, keyword=excluded.keyword, items=excluded.items,
		   item_count=excluded.item_count, extra=excluded.extra, created_ms=excluded.created_ms`,
		entry.Key, entry.Source, entry.Keyword, entry.Items,
		entry.ItemCount, entry.Extra, entry.CreatedMS)
	return err
}

// CleanupSearchCache drops entries older than the cutoff.
func (s *Store) CleanupSearchCache(ctx context.Context, olderThan time.Time) error {
	_, err := s.write.ExecContext(ctx, "DELETE FROM search_cache WHERE created_ms < ?",
		olderThan.UnixMilli())
	return err
}

// TrimToLimit keeps only the newest maxRows requests and returns how many were
// dropped. Body files of dropped rows are reclaimed too.
func (s *Store) TrimToLimit(ctx context.Context, maxRows int) (int64, error) {
	if maxRows <= 0 {
		return 0, nil
	}
	res, err := s.write.ExecContext(ctx,
		`DELETE FROM requests WHERE rowid NOT IN (
		   SELECT rowid FROM requests ORDER BY started_ms DESC LIMIT ?)`, maxRows)
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	if affected > 0 {
		s.removeOrphanBodies(ctx)
	}
	return affected, nil
}

// ClearAll wipes every captured request and WebSocket frame. Search results are
// kept: they are a cache, not capture data.
func (s *Store) ClearAll(ctx context.Context) (int64, error) {
	res, err := s.write.ExecContext(ctx, "DELETE FROM requests")
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	if _, err := s.write.ExecContext(ctx, "DELETE FROM ws_frames"); err != nil {
		return affected, err
	}
	s.removeOrphanBodies(ctx)
	return affected, nil
}

// Delete removes one request by id and reclaims any external body files.
func (s *Store) Delete(ctx context.Context, id string) error {
	res, err := s.write.ExecContext(ctx, "DELETE FROM requests WHERE request_id = ?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.removeOrphanBodies(ctx)
	}
	return nil
}

// Clear removes records matching the filters; both empty clears everything.
func (s *Store) Clear(ctx context.Context, appid, session string) (int64, error) {
	where := []string{"1=1"}
	args := []any{}
	if appid != "" {
		where = append(where, "appid = ?")
		args = append(args, appid)
	}
	if session != "" {
		where = append(where, "session_id = ?")
		args = append(args, session)
	}
	res, err := s.write.ExecContext(ctx,
		"DELETE FROM requests WHERE "+strings.Join(where, " AND "), args...)
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	if affected > 0 {
		s.removeOrphanBodies(ctx)
	}
	return affected, nil
}

// Cleanup deletes records older than the cutoff and removes body files that no
// longer belong to any record.
func (s *Store) Cleanup(ctx context.Context, olderThan time.Time) error {
	if _, err := s.write.ExecContext(ctx, "DELETE FROM requests WHERE started_ms < ?",
		olderThan.UnixMilli()); err != nil {
		return err
	}
	s.removeOrphanBodies(ctx)
	return nil
}

// removeOrphanBodies deletes files under bodiesDir that the database no longer
// references, so deleting records also reclaims their payloads.
func (s *Store) removeOrphanBodies(ctx context.Context) {
	if s.bodiesDir == "" {
		return
	}
	alive := map[string]bool{}
	rows, err := s.read.QueryContext(ctx,
		"SELECT body_file, req_file FROM requests WHERE body_file <> '' OR req_file <> ''")
	if err != nil {
		return
	}
	for rows.Next() {
		var bodyFile, reqFile sql.NullString
		if err := rows.Scan(&bodyFile, &reqFile); err != nil {
			continue
		}
		if bodyFile.Valid && bodyFile.String != "" {
			alive[filepath.Clean(bodyFile.String)] = true
		}
		if reqFile.Valid && reqFile.String != "" {
			alive[filepath.Clean(reqFile.String)] = true
		}
	}
	rows.Close()

	if wsRows, err := s.read.QueryContext(ctx,
		"SELECT payload_file FROM ws_frames WHERE payload_file <> ''"); err == nil {
		for wsRows.Next() {
			var pf sql.NullString
			if err := wsRows.Scan(&pf); err == nil && pf.Valid && pf.String != "" {
				alive[filepath.Clean(pf.String)] = true
			}
		}
		wsRows.Close()
	}

	entries, err := os.ReadDir(s.bodiesDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".tmp") {
			continue // an in-flight write
		}
		path := filepath.Clean(filepath.Join(s.bodiesDir, name))
		if !alive[path] {
			_ = os.Remove(path)
		}
	}
}

// HeadersJSON marshals a header map for storage.
func HeadersJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}
