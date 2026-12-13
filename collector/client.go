// Package collector transfers api-go log archives without decoding them on the sender.
package collector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/api-go/cast"
	"github.com/api-go/log"
	"github.com/api-go/safe"
)

type Cursor struct {
	RangeBytes       int64
	IndexedFromStart bool
	FirstTime        int64
	LastTime         int64
	Block            int64
	Dict             int64
}

type Client struct {
	URL   string
	Token *safe.SafeBuf
	HTTP  *http.Client
}

func (c Client) call(ctx context.Context, method, path string, body io.Reader, headers map[string]string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.URL, "/")+path, body)
	if err != nil {
		return err
	}
	if c.Token == nil {
		return errors.New("log collector token missing")
	}
	secret := c.Token.Open()
	defer secret.Close()
	req.Header.Set("Authorization", "Bearer "+secret.String())
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	client := c.HTTP
	if client == nil {
		client = defaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return HTTPError{Status: resp.StatusCode}
	}
	var responseLimit int64 = 8 << 20
	if strings.HasPrefix(path, "/recent?") {
		responseLimit = 32 << 20
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, responseLimit+1))
	if int64(len(bodyBytes)) > responseLimit {
		return errors.New("log collector response exceeds size limit")
	}
	if err != nil {
		return err
	}
	return cast.UnmarshalJSON(bodyBytes, out)
}

var defaultClient = &http.Client{
	Timeout:       20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// SendFile resumes at the receiver's durable cursor. limit bounds the work
// done on old archives before the sender checks the active file again.
func (c Client) SendFile(ctx context.Context, app, path string, limit int) error {
	_, err := c.sendFileBatch(ctx, app, path, limit)
	return err
}

// A full batch may have more data. Its caller can continue immediately.
func (c Client) sendFileBatch(ctx context.Context, app, path string, limit int) (bool, error) {
	id, err := log.ArchiveID(path)
	if err != nil {
		return false, err
	}
	endpoint := "/archive/" + app + "/" + id
	var cursor Cursor
	if err := c.call(ctx, http.MethodGet, endpoint, nil, nil, &cursor); err != nil {
		return false, err
	}
	for range limit {
		block, delta, err := log.ReadArchiveTransfer(path, id, cursor.Block, cursor.Dict)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		headers := map[string]string{
			"Archive-Offset": cast.String(cursor.Block), "Dictionary-Offset": cast.String(cursor.Dict),
			"Dictionary-Length": cast.String(len(delta)),
		}
		body := io.MultiReader(bytes.NewReader(delta), bytes.NewReader(block))
		var next Cursor
		if err := c.call(ctx, http.MethodPut, endpoint, body, headers, &next); err != nil {
			return false, err
		}
		if next.Block < cursor.Block+int64(len(block)) || next.Dict < cursor.Dict+int64(len(delta)) {
			return false, errors.New("log collector did not advance cursor")
		}
		cursor = next
	}
	return limit > 0, nil
}

func (c Client) Run(ctx context.Context, app string, conf log.Config) {
	current, err := log.LogPath(conf, time.Now())
	if err != nil || conf.NoCompress || !validApp.MatchString(app) {
		return
	}
	dir := filepath.Dir(current)
	prefix := filepath.Base(conf.File) + "."
	retry := time.Second
	for ctx.Err() == nil {
		current, _ = log.LogPath(conf, time.Now())
		var more bool
		var err error
		if conf.SplitTag != "" {
			// ReadDir provides filename order. The configured day tags sort oldest first.
			entries, readErr := os.ReadDir(dir)
			if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				err = readErr
			}
			for _, entry := range entries {
				path := filepath.Join(dir, entry.Name())
				if path == filepath.Clean(current) || entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) || !strings.HasSuffix(entry.Name(), ".gz") {
					continue
				}
				more, err = c.sendFileBatch(ctx, app, path, 128)
				if errors.Is(err, os.ErrNotExist) {
					err = nil
				}
				if more || err != nil {
					break
				}
			}
		}
		if !more && err == nil {
			more, err = c.sendFileBatch(ctx, app, current, 128)
			if errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		}
		if err == nil {
			retry = time.Second
			if more {
				continue
			}
		}
		pause := time.NewTimer(retry)
		select {
		case <-ctx.Done():
			pause.Stop()
			return
		case <-pause.C:
		}
		if err != nil {
			retry = min(2*retry, 15*time.Second)
		}
	}
}

type HTTPError struct{ Status int }

func (e HTTPError) Error() string { return fmt.Sprintf("log collector returned HTTP %d", e.Status) }
