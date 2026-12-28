package collector

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/api-go/cast"
	"github.com/api-go/file"
	"github.com/api-go/log"
	"github.com/api-go/safe"
)

var validApp = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_.-]{0,127}$`)
var validID = regexp.MustCompile(`^[0-9a-f]{32}$`)

const maxTransfer = 74 << 20

// Server ingests archives with a write credential. Queries require a separate
// read credential so individual applications cannot read other services' logs.
type Server struct {
	Index                 *DailyIndex
	seen                  sync.Map
	Dir                   string
	WriteToken, ReadToken *safe.SafeBuf
	mu                    sync.RWMutex
	init                  sync.Once
	uploads               chan struct{}
	searches              chan struct{}
	searchInit            sync.Once
	tailMu                sync.Mutex
	tails                 map[chan struct{}]map[string]bool
	topologyMu            sync.Mutex
	topology              map[[2]string]*CallEdge
	topologySaved         time.Time
	topologySince         time.Time
	topologySnapshotAt    int64
	topologySnapshot      CallTopology
	topologyStreams       chan struct{}
}

// WriteCredential derives the write token scoped to one application.
func WriteCredential(root *safe.SafeBuf, app string) *safe.SafeBuf {
	secret := root.Open()
	defer secret.Close()
	mac := hmac.New(sha256.New, secret.Data)
	_, _ = io.WriteString(mac, "archive-v1:"+app)
	sum := mac.Sum(nil)
	defer safe.ZeroMemory(sum)
	encoded := make([]byte, hex.EncodedLen(len(sum)))
	hex.Encode(encoded, sum)
	return safe.NewSafeBufAndErase(encoded)
}

func authorized(r *http.Request, token *safe.SafeBuf) bool {
	if token == nil {
		return false
	}
	secret := token.Open()
	defer secret.Close()
	return secret.String() != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+secret.String())) == 1
}

func respond(w http.ResponseWriter, value any) {
	data, err := cast.ToJSONBytes(value)
	if err != nil {
		http.Error(w, "could not encode response", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" && r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.URL.Path == "/rebuild" && (r.Method == http.MethodGet || r.Method == http.MethodPost) {
		if (r.Method == http.MethodGet && !authorized(r, s.ReadToken)) || (r.Method == http.MethodPost && !authorized(r, s.WriteToken)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		s.rebuild(w, r)
		return
	}
	if r.Method == "GET" && (r.URL.Path == "/events" || r.URL.Path == "/recent" || r.URL.Path == "/tail" || r.URL.Path == "/summary" || r.URL.Path == "/topology" || r.URL.Path == "/topology-stream") {
		if !authorized(r, s.ReadToken) {
			http.Error(w, "unauthorized", 401)
			return
		}
		if r.URL.Path == "/topology-stream" || (r.URL.Path == "/topology" && r.URL.Query().Get("live") == "1") {
			s.streamTopology(w, r)
		} else if r.URL.Path == "/tail" {
			s.tail(w, r)
		} else if r.URL.Path == "/summary" {
			s.summary(w)
		} else if r.URL.Path == "/recent" || r.URL.Path == "/topology" {
			s.recent(w, r)
		} else {
			s.events(w, r)
		}
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "archive" || !validApp.MatchString(parts[1]) || !validID.MatchString(parts[2]) {
		http.NotFound(w, r)
		return
	}
	if s.WriteToken == nil {
		http.Error(w, "unauthorized", 401)
		return
	}
	credential := WriteCredential(s.WriteToken, parts[1])
	allowed := authorized(r, credential)
	credential.Close()
	if !allowed {
		http.Error(w, "unauthorized", 401)
		return
	}
	root := filepath.Join(s.Dir, parts[1], parts[2])
	switch r.Method {
	case http.MethodGet:
		s.seen.Store(parts[1], time.Now().Unix())
		s.mu.RLock()
		cursor, err := readCursor(root)
		s.mu.RUnlock()
		if err != nil {
			http.Error(w, "could not read cursor", 500)
			return
		}
		respond(w, cursor)
	case http.MethodPut:
		s.init.Do(func() { s.uploads = make(chan struct{}, 2) })
		select {
		case s.uploads <- struct{}{}:
			defer func() { <-s.uploads }()
		default:
			http.Error(w, "collector busy", http.StatusServiceUnavailable)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxTransfer)
		s.commit(w, r, root)
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func readCursor(root string) (Cursor, error) {
	var cursor Cursor
	data, err := file.ReadBytes(filepath.Join(root, "cursor"))
	if errors.Is(err, os.ErrNotExist) {
		return cursor, nil
	}
	if err == nil {
		err = cast.UnmarshalJSON(data, &cursor)
	}
	return cursor, err
}

func appendAt(path string, at int64, data []byte) error {
	fp, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer fp.Close()
	info, err := fp.Stat()
	if err != nil {
		return err
	}
	if info.Size() < at {
		return io.ErrUnexpectedEOF
	}
	if err := fp.Truncate(at); err != nil {
		return err
	}
	if _, err := fp.WriteAt(data, at); err != nil {
		return err
	}
	return fp.Sync()
}

func writeAtomic(path string, value any) error {
	data, err := cast.ToJSONBytes(value)
	if err != nil {
		return err
	}
	fp, err := os.CreateTemp(filepath.Dir(path), ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(fp.Name())
	_, writeErr := fp.Write(data)
	err = errors.Join(writeErr, fp.Sync(), fp.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(fp.Name(), path); err != nil {
		return err
	}
	dir, err := file.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (s *Server) commit(w http.ResponseWriter, r *http.Request, root string) {
	header := func(key string) int64 {
		value := r.Header.Get(key)
		number := cast.Int64(value)
		if value == "" || cast.String(number) != value {
			return -1
		}
		return number
	}
	start := Cursor{Block: header("Archive-Offset"), Dict: header("Dictionary-Offset")}
	delta := header("Dictionary-Length")
	if start.Block < 0 || start.Dict < 0 || delta < 0 || delta > 42<<20 {
		http.Error(w, "invalid archive cursor", 400)
		return
	}
	data, err := io.ReadAll(r.Body)
	if err != nil || delta >= int64(len(data)) || int64(len(data))-delta > 32<<20 || start.Dict > (42<<20)-delta {
		http.Error(w, "invalid archive transfer", 400)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cursor, err := readCursor(root)
	if err != nil {
		http.Error(w, "could not read cursor", 500)
		return
	}
	if start.Block < cursor.Block {
		respond(w, cursor)
		return
	}
	if start.Block != cursor.Block || start.Dict != cursor.Dict {
		http.Error(w, "cursor mismatch", 409)
		return
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		http.Error(w, "could not create archive", 500)
		return
	}
	archive := filepath.Join(root, "logs.gz")
	if err := appendAt(filepath.Join(root, "logs.dict"), cursor.Dict, data[:delta]); err != nil {
		http.Error(w, "could not store dictionary", 500)
		return
	}
	if err := appendAt(archive, cursor.Block, data[delta:]); err != nil {
		http.Error(w, "could not store archive", 500)
		return
	}
	index := make(map[int64][]Event)
	calls := make(map[[2]string]*CallEdge)
	now := time.Now()
	app := filepath.Base(filepath.Dir(root))
	var lowest, highest int64
	end, err := log.DecodeArchiveTransfer(archive, filepath.Base(root), cursor.Block, func(line string) error {
		event, fields := parseEventFields(line)
		addCall(calls, app, event, fields, now.Unix()-topologyRateWindow+1, true)
		if event.Time > 0 {
			if lowest == 0 || event.Time < lowest {
				lowest = event.Time
			}
			highest = max(highest, event.Time)
		}
		indexEvent(index, event)
		return nil
	})
	if err != nil {
		http.Error(w, "archive validation failed", 400)
		return
	}
	// One index file per minute and archive block. The cursor makes all
	// index entries for the block visible together, including after retry.
	if err := writeIndex(root, cursor.Block, index); err != nil {
		http.Error(w, "could not store event index", 500)
		return
	}
	var bounds [24]byte
	binary.LittleEndian.PutUint64(bounds[0:8], uint64(cursor.Block))
	binary.LittleEndian.PutUint64(bounds[8:16], uint64(lowest))
	binary.LittleEndian.PutUint64(bounds[16:24], uint64(highest))
	if err := appendAt(filepath.Join(root, "ranges"), cursor.RangeBytes, bounds[:]); err != nil {
		http.Error(w, "could not store time index", 500)
		return
	}
	if lowest > 0 && (cursor.FirstTime == 0 || lowest < cursor.FirstTime) {
		cursor.FirstTime = lowest
	}
	cursor.LastTime = max(cursor.LastTime, highest)
	cursor.IndexedFromStart = cursor.IndexedFromStart || cursor.Block == 0
	cursor.Block = end
	cursor.Dict += delta
	cursor.RangeBytes += int64(len(bounds))
	if err := writeAtomic(filepath.Join(root, "cursor"), cursor); err != nil {
		http.Error(w, "could not commit archive", 500)
		return
	}
	s.recordTopology(calls, now)
	s.wakeTails(app)
	respond(w, cursor)
}
