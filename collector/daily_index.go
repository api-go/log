package collector

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/api-go/cast"
	"github.com/api-go/file"
	"github.com/api-go/log"
	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/search/query"
)

type IndexPolicy struct {
	Mode   string
	Apps   string
	Fields string
}

const DefaultIndexFields = "info,error,warn,warning,err,message,path,args,request"

func (p IndexPolicy) Valid() bool {
	if p.Mode != "" && p.Mode != "all" && p.Mode != "off" && p.Mode != "selected" {
		return false
	}
	if len(p.Fields) > 2048 || len(p.Apps) > 8192 {
		return false
	}
	for _, app := range indexCSV(p.Apps) {
		if !validApp.MatchString(app) {
			return false
		}
	}
	for _, field := range indexCSV(p.Fields) {
		if len(field) > 64 || strings.ContainsAny(field, "\r\n\x00") {
			return false
		}
	}
	return true
}

func (p IndexPolicy) enabled(app string) bool {
	return p.Mode != "off" && (p.Mode != "selected" || slices.Contains(indexCSV(p.Apps), app))
}

func indexCSV(value string) []string {
	var entries []string
	for _, item := range strings.Split(value, ",") {
		if name := strings.TrimSpace(item); name != "" {
			entries = append(entries, name)
		}
	}
	return entries
}

type DailyIndex struct {
	root            string
	partitionSuffix string
	policy          IndexPolicy
	mu              sync.Mutex
	days            map[string]bleve.Index
	access          sync.RWMutex
	jobMu           sync.Mutex
	job             RebuildStatus
	wake            chan struct{}
}

func NewDailyIndex(root string, policy IndexPolicy) *DailyIndex {
	if policy.Fields == "" || policy.Fields == "info,error,warn,warning,err,message" {
		policy.Fields = DefaultIndexFields
	}
	zone := time.Local.String()
	suffix := ""
	if zone != "UTC" && zone != "Etc/UTC" {
		sum := sha256.Sum256([]byte(zone))
		suffix = fmt.Sprintf("-%x", sum[:8])
	}
	return &DailyIndex{root: root, partitionSuffix: suffix, policy: policy, days: make(map[string]bleve.Index), wake: make(chan struct{}, 1)}
}

func (d *DailyIndex) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var result error
	for _, idx := range d.days {
		result = errors.Join(result, idx.Close())
	}
	clear(d.days)
	return result
}

func indexDay(at int64) string { return time.Unix(at, 0).In(time.Local).Format(time.DateOnly) }

func localMidnight(at int64) time.Time {
	day := time.Unix(at, 0).In(time.Local)
	return time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.Local)
}

// LocalDayRange resolves a calendar date in the collector's configured time zone.
func LocalDayRange(date string) (int64, int64, error) {
	start, err := time.ParseInLocation(time.DateOnly, date, time.Local)
	if err != nil {
		return 0, 0, err
	}
	return start.Unix(), start.AddDate(0, 0, 1).Unix(), nil
}

func (d *DailyIndex) indexDirectory() string {
	return filepath.Join(d.root, ".search"+d.partitionSuffix)
}

func (d *DailyIndex) day(day string, create bool) (bleve.Index, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if idx := d.days[day]; idx != nil {
		return idx, nil
	}
	root := filepath.Join(d.indexDirectory(), day+".bleve")
	var idx bleve.Index
	var err error
	if _, err := os.Stat(root); os.IsNotExist(err) {
		if _, err := os.Stat(root + ".previous"); err == nil {
			if err := os.Rename(root+".previous", root); err != nil {
				return nil, err
			}
		}
	}
	if _, statErr := os.Stat(root); os.IsNotExist(statErr) {
		if !create {
			return nil, nil
		}
		if err := file.Mkdir(filepath.Dir(root)); err != nil {
			return nil, err
		}
		mapping := bleve.NewIndexMapping()
		doc := bleve.NewDocumentStaticMapping()
		for _, field := range []string{"app", "traceid", "userid", "clientip", "sessionid", "deviceid"} {
			m := bleve.NewKeywordFieldMapping()
			m.Store, m.IncludeInAll, m.IncludeTermVectors = false, false, false
			doc.AddFieldMappingsAt(field, m)
		}
		stamp := bleve.NewNumericFieldMapping()
		stamp.Store = false
		doc.AddFieldMappingsAt("time", stamp)
		body := bleve.NewTextFieldMapping()
		body.Store, body.IncludeInAll, body.IncludeTermVectors = false, false, false
		doc.AddFieldMappingsAt("text", body)
		mapping.DefaultMapping = doc
		idx, err = bleve.New(root, mapping)
	} else if statErr != nil {
		return nil, statErr
	} else {
		idx, err = bleve.Open(root)
	}
	if err == nil {
		d.days[day] = idx
	}
	return idx, err
}

type logArchive struct {
	app, name string
	modified  int64
	cursor    Cursor
}

func (d *DailyIndex) indexCheckpoint(root string) string {
	return filepath.Join(root, "search-offset"+d.partitionSuffix)
}
func (d *DailyIndex) indexedOffset(root string) int64 {
	text, _ := file.Read(d.indexCheckpoint(root))
	return cast.Int64(strings.TrimSpace(text))
}

func (d *DailyIndex) Run(ctx context.Context) {
	pulse := time.NewTicker(2 * time.Second)
	defer pulse.Stop()
	for {
		if err := d.catchUp(ctx); err != nil && ctx.Err() == nil {
			log.Warning("log search index update failed", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-d.wake:
			d.runRebuild(ctx)
		case <-pulse.C:
		}
	}
}

// Indexing advances only across durable archive cursors. Ingestion does not
// acquire the index lock or wait for Bleve.
func (d *DailyIndex) catchUp(ctx context.Context) error {
	if d.policy.Mode == "off" {
		return nil
	}
	apps, err := os.ReadDir(d.root)
	if err != nil {
		return err
	}
	left := 8
	for _, app := range apps {
		name := app.Name()
		if !app.IsDir() || !validApp.MatchString(name) || !d.policy.enabled(name) {
			continue
		}
		archives, err := os.ReadDir(filepath.Join(d.root, name))
		if err != nil {
			return err
		}
		for _, stream := range archives {
			if !stream.IsDir() || !validID.MatchString(stream.Name()) {
				continue
			}
			root := filepath.Join(d.root, name, stream.Name())
			cursor, err := readCursor(root)
			if err != nil {
				return err
			}
			offset := d.indexedOffset(root)
			if offset >= cursor.Block {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if offset == 0 && d.partitionSuffix != "" && file.Exists(filepath.Join(root, "search-offset")) {
				if err := d.indexArchive(ctx, dailyBatches{}, indexCSV(strings.ToLower(d.policy.Fields)), nil, name, stream.Name(), root, cursor, 0, 0); err != nil {
					return err
				}
				if err := writeAtomic(d.indexCheckpoint(root), cursor.Block); err != nil {
					return err
				}
			} else if err := d.indexBlock(ctx, name, stream.Name(), root, offset, cursor.Block); err != nil {
				return err
			}
			left--
			if left == 0 {
				return nil
			}
		}
	}
	return nil
}

type dailyBatch struct {
	index bleve.Index
	batch *bleve.Batch
}

type dailyBatches map[string]dailyBatch

func (b dailyBatches) flush() error {
	for day, entry := range b {
		if err := entry.index.Batch(entry.batch); err != nil {
			return err
		}
		delete(b, day)
	}
	return nil
}

func (d *DailyIndex) indexBlock(ctx context.Context, app, archive, root string, offset, end int64) error {
	batches := dailyBatches{}
	fields := indexCSV(strings.ToLower(d.policy.Fields))
	next, err := log.VisitArchiveBlock(filepath.Join(root, "logs.gz"), offset, end, func(row int, line string, _ func(func(log.ViewField)) string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return d.indexRecord(batches, fields, nil, app, archive, offset, row, line)
	})
	if err != nil {
		return err
	}
	if err := batches.flush(); err != nil {
		return err
	}
	return writeAtomic(d.indexCheckpoint(root), next)
}

func (d *DailyIndex) indexRecord(batches dailyBatches, textFields []string, days map[string]bool, app, archive string, offset int64, row int, line string) error {
	event, fields := parseEventFields(line)
	day := indexDay(event.Time)
	if event.Time <= 0 || (days != nil && !days[day]) {
		return nil
	}
	doc := map[string]any{"app": app, "time": float64(event.Time)}
	var body []string
	for name, value := range fields {
		if key := log.CorrelationField(name); key != "" {
			if value := cast.String(value); ValidLogFieldFilter(key, value) {
				doc[key] = value
			}
		} else if value != nil && slices.Contains(textFields, strings.ToLower(name)) {
			text, ok := value.(string)
			if !ok {
				text, _ = cast.ToJSON(value)
			}
			body = append(body, recentPreview(text))
		}
	}
	if len(body) > 0 {
		doc["text"] = strings.Join(body, "\n")
	}
	entry, ok := batches[day]
	if !ok {
		idx, err := d.day(day, true)
		if err != nil {
			return err
		}
		entry = dailyBatch{idx, idx.NewBatch()}
		batches[day] = entry
	}
	return entry.batch.Index(recordID(app, archive, offset, row), doc)
}

func (d *DailyIndex) search(ctx context.Context, root string, archives []logArchive, field, value, text string, from, to int64, limit int) (RecentResult, bool, error) {
	d.access.RLock()
	defer d.access.RUnlock()
	var result RecentResult
	if (field == "" && text == "") || from == 0 || d.policy.Mode == "off" {
		return result, false, nil
	}
	apps := map[string]bool{}
	committed := map[string]int64{}
	for _, a := range archives {
		if !d.policy.enabled(a.app) || d.indexedOffset(filepath.Join(root, a.app, a.name)) < a.cursor.Block {
			return result, false, nil
		}
		apps[a.app] = true
		committed[a.app+"/"+a.name] = a.cursor.Block
	}
	result.Events = []RecentEvent{}
	if len(apps) == 0 {
		return result, true, nil
	}
	var terms []query.Query
	for app := range apps {
		term := bleve.NewTermQuery(app)
		term.SetField("app")
		terms = append(terms, term)
	}
	start, end := float64(from), float64(to)
	include, exclude := true, false
	window := bleve.NewNumericRangeInclusiveQuery(&start, &end, &include, &exclude)
	window.SetField("time")
	conditions := []query.Query{bleve.NewDisjunctionQuery(terms...), window}
	if field != "" {
		exact := bleve.NewTermQuery(value)
		exact.SetField(field)
		conditions = append(conditions, exact)
	}
	if text != "" {
		match := bleve.NewMatchQuery(text)
		match.SetField("text")
		match.SetOperator(query.MatchQueryOperatorAnd)
		conditions = append(conditions, match)
	}
	filter := bleve.NewConjunctionQuery(conditions...)
	for day := localMidnight(from); day.Unix() < to; day = day.AddDate(0, 0, 1) {
		idx, err := d.day(indexDay(day.Unix()), false)
		if err != nil {
			return result, false, err
		}
		if idx == nil {
			continue
		}
		req := bleve.NewSearchRequestOptions(filter, limit, 0, false)
		req.SortBy([]string{"-time", "_id"})
		hits, err := idx.SearchInContext(ctx, req)
		if err != nil {
			return result, false, err
		}
		type requestedBlock struct {
			app, stream string
			offset      int64
		}
		blocks := map[requestedBlock]map[int]bool{}
		for _, hit := range hits.Hits {
			parts := strings.Split(hit.ID, "/")
			if len(parts) != 4 || !validApp.MatchString(parts[0]) || !validID.MatchString(parts[1]) || committed[parts[0]+"/"+parts[1]] == 0 {
				continue
			}
			block := requestedBlock{parts[0], parts[1], cast.Int64(parts[2])}
			if blocks[block] == nil {
				blocks[block] = map[int]bool{}
			}
			blocks[block][cast.Int(parts[3])] = true
		}
		for block, rows := range blocks {
			_, err := log.VisitArchiveBlock(filepath.Join(root, block.app, block.stream, "logs.gz"), block.offset, committed[block.app+"/"+block.stream], func(row int, line string, render func(func(log.ViewField)) string) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if rows[row] {
					result.Events = append(result.Events, makeRecentEvent(recordID(block.app, block.stream, block.offset, row), block.app, parseEvent(line), render))
				}
				return nil
			})
			if err != nil {
				return result, false, err
			}
		}
	}
	sortRecentLogs(&result, limit)
	return result, true, nil
}
