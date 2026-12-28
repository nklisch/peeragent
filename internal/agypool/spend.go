package agypool

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nklisch/peeragent/internal/gemini"

	// A pure-Go SQLite: no cgo, so every platform's build stays plain.
	_ "modernc.org/sqlite"
)

// An account's token spend, read offline from agy's own conversation stores
// beneath the account's folder (antigravity-acp/conversations/*.db). Each
// store keeps a protobuf blob per generation (gen_metadata.data) and per step
// (steps.metadata) with the tokens it used; the reader decodes those with a
// small varint reader, merges the copies a retry or a step leaves of one
// generation, and names each record's model from the stores' own metadata or
// a table of known model ids. It follows T3 Code's Antigravity usage reader.
//
// It opens the stores read-only, reads nothing else in the folder (never the
// credential), and calls nothing. What it gives is spend history, not quota
// left: Google does not say what its quota is counted in.

// SpendRecord is the tokens one generation used.
type SpendRecord struct {
	At         time.Time
	Model      string
	Input      int64 // input not served from the cache
	Cached     int64 // input served from the cache
	CacheWrite int64 // input written to the cache
	Output     int64
}

// Group is the quota group the record's model counts against.
func (r SpendRecord) Group() string { return gemini.QuotaGroup(r.Model) }

// SpendReader reads accounts' spend, keeping each store's decoded records
// until its size or modification time (or its write-ahead log's) changes, and
// of one that changed reads only the rows it gained. A live conversation is
// written to all the time and holds tens of megabytes of context: read whole
// at each look, a dozen of them were hundreds of gigabytes a day.
type SpendReader struct {
	mu    sync.Mutex
	cache map[string]cachedStore
}

type cachedStore struct {
	fingerprint string
	data        storeData
	live        *liveStore // while it may still gain rows
}

// liveStore is what was decoded of a store that is being written to.
type liveStore struct {
	generations, steps []indexedMetadata
	trajectory         *time.Time
}

// liveFor is how long after its last write a store's decoded rows are kept.
const liveFor = 10 * time.Minute

// lastRowsAgain rows at the end are read again: agy writes a step, and a
// generation's usage, before they are complete.
const lastRowsAgain = 8

// settled gives the rows that need no second reading, and the index after which
// to read on.
func settled(rows []indexedMetadata) ([]indexedMetadata, int64) {
	if len(rows) <= lastRowsAgain {
		return nil, -1
	}
	rows = rows[:len(rows)-lastRowsAgain]
	return rows, rows[len(rows)-1].idx
}

// storeData is what one store holds: its usage candidates and the model
// names its metadata pairs with model ids.
type storeData struct {
	candidates []spendCandidate
	models     map[int]string // "" marks an id seen with two models
}

type spendCandidate struct {
	record           SpendRecord
	modelID          int
	modelQuality     int
	timestampQuality int
	keys             []string
}

// NewSpendReader makes a reader with an empty cache.
func NewSpendReader() *SpendReader { return &SpendReader{cache: map[string]cachedStore{}} }

// ConversationsDir is where agy keeps an account folder's conversations.
func ConversationsDir(accountDir string) string {
	return filepath.Join(accountDir, gemini.AppDataDir, "conversations")
}

// Read returns the spend recorded in an account folder's conversation stores
// at or after since, oldest first; a store last written before since holds none
// and is not opened. A store that cannot be read is skipped and named in the error, with what the others hold.
func (r *SpendReader) Read(accountDir string, since time.Time) ([]SpendRecord, error) {
	root := ConversationsDir(accountDir)
	var paths []string
	var problems []string
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if path != root || !errors.Is(err, fs.ErrNotExist) {
				problems = append(problems, path)
			}
			return nil
		}
		// Symbolic links are neither followed nor read.
		if entry.Type()&fs.ModeSymlink == 0 && entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), ".db") {
			paths = append(paths, path)
		}
		return nil
	})
	sort.Strings(paths)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cache == nil {
		r.cache = map[string]cachedStore{}
	}
	var stores []storeData
	models := map[int]string{}
	for _, path := range paths {
		data, err := r.store(path, since)
		if err != nil {
			problems = append(problems, path)
			continue
		}
		if data.candidates == nil {
			continue
		}
		for id, model := range data.models {
			rememberModel(models, id, model)
		}
		stores = append(stores, data)
	}
	// Forget stores under this folder that are gone.
	seen := map[string]bool{}
	for _, path := range paths {
		seen[path] = true
	}
	for path := range r.cache {
		if strings.HasPrefix(path, root+string(filepath.Separator)) && !seen[path] {
			delete(r.cache, path)
		}
	}
	records := mergeSpend(stores, models, since)
	if len(problems) > 0 {
		return records, fmt.Errorf("could not read %d conversation store(s): %s", len(problems), strings.Join(problems, ", "))
	}
	return records, nil
}

func fingerprint(path string) (string, time.Time, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", time.Time{}, err
	}
	print, modified := fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano()), info.ModTime()
	if wal, err := os.Stat(path + "-wal"); err == nil {
		print += fmt.Sprintf("/%d:%d", wal.Size(), wal.ModTime().UnixNano())
		if wal.ModTime().After(modified) {
			modified = wal.ModTime()
		}
	}
	return print, modified, nil
}

func (r *SpendReader) store(path string, since time.Time) (storeData, error) {
	print, modified, err := fingerprint(path)
	if err != nil {
		return storeData{}, err
	}
	if modified.Before(since) {
		delete(r.cache, path)
		return storeData{}, nil
	}
	cached, ok := r.cache[path]
	if ok && cached.fingerprint == print {
		if cached.live != nil && time.Since(modified) > liveFor {
			cached.live = nil
			r.cache[path] = cached
		}
		return cached.data, nil
	}
	data, live, err := readStore(path, modified, cached.live)
	if err != nil {
		return storeData{}, err
	}
	if time.Since(modified) > liveFor {
		live = nil
	}
	r.cache[path] = cachedStore{fingerprint: print, data: data, live: live}
	return data, nil
}

// readStore decodes one conversation store, opened read-only. A database
// that is not a conversation store (agy's conversation_summaries.db index)
// gives no candidates. before is what an earlier reading of it decoded.
func readStore(path string, modified time.Time, before *liveStore) (storeData, *liveStore, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return storeData{}, nil, err
	}
	dsn := readOnlyStoreURI(filepath.ToSlash(abs))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return storeData{}, nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tables := map[string]bool{}
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		return storeData{}, nil, err
	}
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil {
			tables[name] = true
		}
	}
	rows.Close()
	if !tables["gen_metadata"] && !tables["steps"] {
		return storeData{}, nil, nil
	}
	if before == nil {
		before = &liveStore{}
	}
	var generations, steps []indexedMetadata
	if tables["gen_metadata"] {
		kept, after := settled(before.generations)
		if generations, err = readMetadata(db, "SELECT idx, data FROM gen_metadata WHERE idx > ? ORDER BY idx", after, false); err != nil {
			return storeData{}, nil, err
		}
		generations = append(kept[:len(kept):len(kept)], generations...)
	}
	trajectory := before.trajectory
	if trajectory == nil && tables["trajectory_metadata_blob"] {
		blobs, err := db.Query("SELECT data FROM trajectory_metadata_blob")
		if err != nil {
			return storeData{}, nil, err
		}
		for blobs.Next() && trajectory == nil {
			var data []byte
			if blobs.Scan(&data) != nil {
				continue
			}
			if message, err := parseFields(data); err == nil {
				trajectory = timestampOf(message.nested(2))
			}
		}
		blobs.Close()
	}
	if tables["steps"] {
		kept, after := settled(before.steps)
		if steps, err = readMetadata(db, "SELECT idx, metadata FROM steps WHERE metadata IS NOT NULL AND idx > ? ORDER BY idx", after, true); err != nil {
			return storeData{}, nil, err
		}
		steps = append(kept[:len(kept):len(kept)], steps...)
	}
	data := storeData{models: map[int]string{}}
	for _, entry := range append(append([]indexedMetadata{}, generations...), steps...) {
		if entry.meta.modelID > 0 && concreteModel(entry.meta.model) {
			rememberModel(data.models, entry.meta.modelID, entry.meta.model)
		}
	}
	data.candidates = spendCandidates(path, generations, steps, trajectory, modified)
	if data.candidates == nil {
		data.candidates = []spendCandidate{}
	}
	return data, &liveStore{generations: generations, steps: steps, trajectory: trajectory}, nil
}

type indexedMetadata struct {
	idx  int64
	meta metadata
}

// readMetadata reads one row at a time: a generation's blob can hold
// megabytes of context.
func readMetadata(db *sql.DB, query string, after int64, step bool) ([]indexedMetadata, error) {
	rows, err := db.Query(query, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []indexedMetadata
	for rows.Next() {
		var idx int64
		var data []byte
		if err := rows.Scan(&idx, &data); err != nil {
			return nil, err
		}
		meta, err := decodeMetadata(data, step)
		if err != nil {
			return nil, err
		}
		out = append(out, indexedMetadata{idx: idx, meta: meta})
	}
	return out, rows.Err()
}

// ---- protobuf ----

// pbValue is a varint (bytes nil) or a length-delimited field.
type pbValue struct {
	n     uint64
	bytes []byte
	isLen bool
}

type pbFields map[int][]pbValue

var errProtobuf = errors.New("not an Antigravity protobuf message")

func parseFields(data []byte) (pbFields, error) {
	out := pbFields{}
	offset := 0
	varint := func() (uint64, error) {
		var value uint64
		for shift := uint(0); shift < 70; shift += 7 {
			if offset >= len(data) {
				return 0, errProtobuf
			}
			b := data[offset]
			offset++
			if shift == 63 && b > 1 {
				return 0, errProtobuf
			}
			value |= uint64(b&127) << shift
			if b < 128 {
				return value, nil
			}
		}
		return 0, errProtobuf
	}
	for offset < len(data) {
		tag, err := varint()
		if err != nil {
			return nil, err
		}
		number, wire := int(tag>>3), tag&7
		if number == 0 {
			return nil, errProtobuf
		}
		switch wire {
		case 0:
			n, err := varint()
			if err != nil {
				return nil, err
			}
			out[number] = append(out[number], pbValue{n: n})
		case 1, 5:
			size := 8
			if wire == 5 {
				size = 4
			}
			if size > len(data)-offset {
				return nil, errProtobuf
			}
			offset += size
		case 2:
			size, err := varint()
			if err != nil || size > uint64(len(data)-offset) {
				return nil, errProtobuf
			}
			out[number] = append(out[number], pbValue{bytes: data[offset : offset+int(size)], isLen: true})
			offset += int(size)
		default:
			return nil, errProtobuf
		}
	}
	return out, nil
}

// number is the field's first varint, or 0.
func (f pbFields) number(key int) int64 {
	if values := f[key]; len(values) > 0 && !values[0].isLen && values[0].n < 1<<53 {
		return int64(values[0].n)
	}
	return 0
}

func (f pbFields) raw(key int) ([]byte, bool) {
	if values := f[key]; len(values) > 0 && values[0].isLen {
		return values[0].bytes, true
	}
	return nil, false
}

// nested is the message in a field; a missing or broken one is empty.
func (f pbFields) nested(key int) pbFields {
	data, ok := f.raw(key)
	if !ok {
		return pbFields{}
	}
	message, err := parseFields(data)
	if err != nil {
		return pbFields{}
	}
	return message
}

func (f pbFields) text(key int) string {
	data, ok := f.raw(key)
	if !ok || !utf8.Valid(data) {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func timestampOf(f pbFields) *time.Time {
	seconds := f.number(1)
	if seconds <= 0 {
		return nil
	}
	at := time.Unix(seconds, f.number(2)/1_000_000*1_000_000).UTC()
	return &at
}

// ---- metadata ----

type metadata struct {
	model   string
	modelID int
	at      *time.Time
	usages  []pbFields
}

func decodeMetadata(data []byte, step bool) (metadata, error) {
	root, err := parseFields(data)
	if err != nil {
		return metadata{}, err
	}
	if _, ok := root.raw(1); !step && !ok {
		return metadata{}, errors.New("missing Antigravity generation metadata")
	}
	body, model := root, root.nested(24)
	usageKey, retryKey, nameKeys, idKey := 9, 28, [2]int{12, 8}, 1
	if !step {
		body = root.nested(1)
		model = body
		usageKey, retryKey, nameKeys, idKey = 4, 17, [2]int{19, 21}, 3
	}
	var meta metadata
	var primary pbFields
	if usage, ok := body.raw(usageKey); ok {
		if primary, err = parseFields(usage); err != nil {
			return metadata{}, err
		}
		meta.usages = append(meta.usages, primary)
	}
	for _, retry := range body[retryKey] {
		if !retry.isLen {
			return metadata{}, errProtobuf
		}
		message, err := parseFields(retry.bytes)
		if err != nil {
			return metadata{}, err
		}
		if usage, ok := message.raw(2); ok {
			parsed, err := parseFields(usage)
			if err != nil {
				return metadata{}, err
			}
			meta.usages = append(meta.usages, parsed)
		}
	}
	names := []string{modelName(model.text(nameKeys[0])), modelName(model.text(nameKeys[1]))}
	for _, name := range names {
		if concreteModel(name) {
			meta.model = name
			break
		}
	}
	if meta.model == "" {
		for _, name := range names {
			if name != "" && !strings.HasPrefix(name, "model_") && !strings.HasPrefix(name, "model-") {
				meta.model = name
				break
			}
		}
	}
	meta.modelID = int(model.number(idKey))
	if meta.modelID == 0 && primary != nil {
		meta.modelID = int(primary.number(1))
	}
	if step {
		meta.at = timestampOf(body.nested(8))
		if meta.at == nil {
			meta.at = timestampOf(body.nested(1))
		}
	} else {
		meta.at = timestampOf(body.nested(9).nested(4))
	}
	return meta, nil
}

func spendCandidates(path string, generations, steps []indexedMetadata, trajectory *time.Time, modified time.Time) []spendCandidate {
	byIdx := map[int64]metadata{}
	for _, entry := range generations {
		byIdx[entry.idx] = entry.meta
	}
	session := strings.TrimSuffix(filepath.Base(path), ".db")
	var out []spendCandidate
	for _, source := range []struct {
		name    string
		entries []indexedMetadata
	}{{"step", steps}, {"generation", generations}} {
		for index, entry := range source.entries {
			for usageIndex, usage := range entry.meta.usages {
				modelID := int(usage.number(1))
				if modelID == 0 {
					modelID = entry.meta.modelID
				}
				matches := func(m metadata) bool { return modelID == 0 || m.modelID == modelID }
				model := ""
				generation, hasGeneration := byIdx[entry.idx]
				switch {
				case matches(entry.meta) && entry.meta.model != "":
					model = entry.meta.model
				case source.name == "step" && hasGeneration && matches(generation):
					model = generation.model
				}
				output := max(usage.number(3), usage.number(9)+usage.number(10))
				record := SpendRecord{Model: model, Input: usage.number(2), Cached: usage.number(5), CacheWrite: usage.number(4), Output: output}
				if record.Input+record.Cached+record.CacheWrite+record.Output == 0 {
					continue
				}
				candidate := spendCandidate{record: record, modelID: modelID}
				switch {
				case entry.meta.at != nil:
					candidate.record.At, candidate.timestampQuality = *entry.meta.at, 2
				case trajectory != nil:
					candidate.record.At, candidate.timestampQuality = *trajectory, 1
				default:
					candidate.record.At = modified.UTC()
				}
				switch {
				case concreteModel(model):
					candidate.modelQuality = 4
				case model != "":
					candidate.modelQuality = 1
				}
				for _, key := range []int{11, 12, 7} {
					if id := usage.text(key); id != "" {
						candidate.keys = append(candidate.keys, fmt.Sprintf("%d:%s", key, id))
					}
				}
				if len(candidate.keys) == 0 {
					candidate.keys = []string{fmt.Sprintf("%s:%s:%d:%d", session, source.name, index, usageIndex)}
				}
				out = append(out, candidate)
			}
		}
	}
	return out
}

// mergeSpend names each candidate's model and merges the candidates one
// generation left more than once (a step and its generation, a retry seen
// twice), keeping the largest count of each kind.
func mergeSpend(stores []storeData, models map[int]string, since time.Time) []SpendRecord {
	var groups []spendCandidate
	parent := []int{}
	find := func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	owner := map[string]int{}
	for _, store := range stores {
		for _, candidate := range store.candidates {
			learned, known := models[candidate.modelID]
			fallback := ""
			if !known || learned != "" {
				fallback = knownModelIDs[candidate.modelID]
			}
			switch {
			case candidate.modelQuality == 4:
			case learned != "":
				candidate.record.Model, candidate.modelQuality = learned, 3
			case fallback != "":
				candidate.record.Model, candidate.modelQuality = fallback, 2
			case candidate.record.Model != "":
			case candidate.modelID > 0:
				candidate.record.Model = fmt.Sprintf("antigravity-model-%d", candidate.modelID)
			default:
				candidate.record.Model = "antigravity-unknown"
			}
			index := len(groups)
			groups = append(groups, candidate)
			parent = append(parent, index)
			for _, key := range candidate.keys {
				if other, ok := owner[key]; ok {
					a, b := find(other), find(index)
					if b < a {
						a, b = b, a
					}
					if a != b {
						// a was seen first: it keeps its place.
						groups[a] = mergeCandidates(groups[a], groups[b])
						parent[b] = a
					}
				}
				owner[key] = find(index)
			}
		}
	}
	var out []SpendRecord
	for i, group := range groups {
		if find(i) == i && !group.record.At.Before(since) {
			out = append(out, group.record)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

func mergeCandidates(first, second spendCandidate) spendCandidate {
	merged := first
	if second.modelQuality > first.modelQuality {
		merged.record.Model, merged.modelQuality = second.record.Model, second.modelQuality
	}
	if second.timestampQuality > first.timestampQuality || second.timestampQuality == first.timestampQuality && second.record.At.Before(first.record.At) {
		merged.record.At, merged.timestampQuality = second.record.At, second.timestampQuality
	}
	merged.record.Input = max(first.record.Input, second.record.Input)
	merged.record.Cached = max(first.record.Cached, second.record.Cached)
	merged.record.CacheWrite = max(first.record.CacheWrite, second.record.CacheWrite)
	merged.record.Output = max(first.record.Output, second.record.Output)
	return merged
}

var (
	trailingParens = regexp.MustCompile(`\s*\(([^)]*)\)\s*$`)
	spaces         = regexp.MustCompile(`\s+`)
	claudeName     = regexp.MustCompile(`^claude-(\d+(?:\.\d+)?)-(sonnet|opus|haiku)`)
	concreteName   = regexp.MustCompile(`^(?:gemini-\d|claude-(?:sonnet|opus|haiku)-\d|gpt-)`)
	routerName     = regexp.MustCompile(`^gemini-3-flash-(?:agent(?:-[ab])?|[ab])$`)
)

// modelName turns a display name ("Claude 5.5 Opus (Thinking)") into a model
// id ("claude-opus-5-5-thinking").
func modelName(name string) string {
	if name == "" {
		return ""
	}
	name = spaces.ReplaceAllString(trailingParens.ReplaceAllString(strings.ToLower(name), "-$1"), "-")
	if strings.HasPrefix(name, "claude-") {
		return strings.ReplaceAll(claudeName.ReplaceAllString(name, "claude-$2-$1"), ".", "-")
	}
	return name
}

func concreteModel(model string) bool {
	return concreteName.MatchString(model) && !routerName.MatchString(model)
}

// rememberModel pairs id with model; an id seen with two different models
// is marked "" and named by neither.
func rememberModel(models map[int]string, id int, model string) {
	previous, ok := models[id]
	switch {
	case !ok:
		models[id] = model
	case previous != model && (previous == "" || model == "" || baseModel(previous) != baseModel(model)):
		models[id] = ""
	}
}

var effortSuffix = regexp.MustCompile(`-(?:extra-low|low|medium|high|tiered|control|thinking|agent|orchestrator|trial|n|r)$`)

// baseModel drops an effort or routing suffix: such variants are one model.
func baseModel(model string) string { return effortSuffix.ReplaceAllString(model, "") }

// knownModelIDs names models whose records carry only an id, for stores
// whose metadata never names them. New names are learned from the stores.
var knownModelIDs = map[int]string{
	246: "gemini-2.5-pro", 312: "gemini-2.5-flash", 313: "gemini-2.5-flash-thinking", 329: "gemini-2.5-flash-thinking",
	330: "gemini-2.5-flash-lite", 281: "claude-sonnet-4", 282: "claude-sonnet-4", 290: "claude-opus-4", 291: "claude-opus-4",
	333: "claude-sonnet-4-5", 334: "claude-sonnet-4-5", 340: "claude-haiku-4-5", 341: "claude-haiku-4-5",
	342: "gpt-oss-120b-medium", 1026: "claude-opus-4-6", 1035: "claude-sonnet-4-6",
	1016: "gemini-3.1-pro", 1036: "gemini-3.1-pro", 1037: "gemini-3.1-pro",
	1018: "gemini-3-flash-preview", 1084: "gemini-3-flash-preview", 1047: "gemini-3-flash-preview",
	1020: "gemini-3.5-flash-medium", 1021: "gemini-3.1-flash-image", 1050: "gemini-3.1-flash-lite",
	1071: "gemini-3.6-flash-high", 1072: "gemini-3.6-flash-medium", 1073: "gemini-3.6-flash-low",
	1132: "gemini-3.5-flash-high", 1133: "gemini-3.5-flash-high", 1187: "gemini-3.5-flash-extra-low",
	1196: "gemini-3.6-flash", 1266: "gemini-3.6-flash",
	1298: "gemini-3.7-flash-high", 1299: "gemini-3.7-flash-medium", 1300: "gemini-3.7-flash-low", 1301: "gemini-3.7-flash-tiered",
	1318: "gemini-3.8-flash-high", 1319: "gemini-3.8-flash-medium", 1320: "gemini-3.8-flash-low", 1322: "gemini-3.8-flash-tiered",
	1402: "claude-opus-5-5",
	1417: "gemini-4-argon", 1418: "gemini-4-argon", 1419: "gemini-4-argon",
	1427: "gemini-4-carbon", 1437: "gemini-4-carbon",
	1525: "gemini-4-hydrogen", 1526: "gemini-4-hydrogen", 1527: "gemini-4-hydrogen",
	1532: "gemini-4-neon", 1533: "gemini-4-neon",
	1537: "gemini-pro-orchestrator-neon", 1667: "gemini-pro-orchestrator", 1669: "gemini-4-hydrogen-orchestrator",
}

// ---- per group ----

// GroupSpend is one quota group's tokens on one account in a window.
type GroupSpend struct {
	Group string `json:"group"`
	// Since starts the window: the group's last known reset, else a day ago
	// with SinceReset false.
	Since      time.Time `json:"since"`
	SinceReset bool      `json:"since_reset"`
	Input      int64     `json:"input"`
	Cached     int64     `json:"cached"`
	CacheWrite int64     `json:"cache_write"`
	Output     int64     `json:"output"`
	// LastRanOut, when set, is the tokens the account had used in the
	// window before its last quota stop for the group, at LastRanOutAt: an
	// estimate, since Google does not say what it counts.
	LastRanOut   int64     `json:"last_ran_out,omitempty"`
	LastRanOutAt time.Time `json:"last_ran_out_at,omitzero"`
}

// Total is every token the window counted.
func (g GroupSpend) Total() int64 { return g.Input + g.Cached + g.CacheWrite + g.Output }

// unknownWindow is the window shown for a group with no known reset.
const unknownWindow = 24 * time.Hour

// LastReset is the latest reset at or before now the pool knows for a
// group: a told reset that has passed, carried forward by the period the
// last two show (as NextReset carries it).
func LastReset(resets []Reset, now time.Time) (time.Time, bool) {
	var last time.Time
	for _, reset := range resets {
		if !reset.At.After(now) {
			last = reset.At
		}
	}
	if next, ok := NextReset(resets, now); ok && len(resets) >= 2 {
		period := resets[len(resets)-1].At.Sub(resets[len(resets)-2].At)
		if candidate := next.Add(-period); !candidate.After(now) && candidate.After(last) {
			last = candidate
		}
	}
	return last, !last.IsZero()
}

// SpendSince is how far back AccountSpend looks for this account: its groups'
// windows, and the window of each one's last passed quota stop.
func SpendSince(st AccountState, now time.Time) time.Time {
	since := now.Add(-unknownWindow)
	for _, group := range Groups {
		resets := st.Groups[group].Resets
		if last, ok := LastReset(resets, now); ok && last.Before(since) {
			since = last
		}
		if start, _, ok := lastStop(resets, now); ok && start.Before(since) {
			since = start
		}
	}
	return since
}

// lastStop is the last quota stop that has passed, and the reset before it: the
// window the account ran out in. There is none where no reset before it is known.
func lastStop(resets []Reset, now time.Time) (start, stop time.Time, ok bool) {
	for i := len(resets) - 1; i >= 0; i-- {
		if stop = resets[i].Told; stop.After(now) {
			continue
		}
		for _, reset := range resets {
			if reset.At.Before(stop) {
				start = reset.At
			}
		}
		return start, stop, !start.IsZero()
	}
	return start, stop, false
}

// AccountSpend sums an account's records per quota group since each group's
// last known reset, with the estimate of what its last quota stop came at.
func AccountSpend(records []SpendRecord, st AccountState, now time.Time) []GroupSpend {
	var out []GroupSpend
	for _, group := range Groups {
		state := st.Groups[group]
		spend := GroupSpend{Group: group, Since: now.Add(-unknownWindow)}
		if last, ok := LastReset(state.Resets, now); ok {
			spend.Since, spend.SinceReset = last, true
		}
		for _, record := range records {
			if record.Group() != group || record.At.Before(spend.Since) || record.At.After(now) {
				continue
			}
			spend.Input += record.Input
			spend.Cached += record.Cached
			spend.CacheWrite += record.CacheWrite
			spend.Output += record.Output
		}
		if start, stop, ok := lastStop(state.Resets, now); ok {
			for _, record := range records {
				if record.Group() == group && !record.At.Before(start) && !record.At.After(stop) {
					spend.LastRanOut += record.Input + record.Cached + record.CacheWrite + record.Output
				}
			}
			if spend.LastRanOut > 0 {
				spend.LastRanOutAt = stop
			}
		}
		out = append(out, spend)
	}
	return out
}

// readOnlyStoreURI is the SQLite address that opens an absolute,
// slash-separated path read-only. The authority stays empty: SQLite as built
// here refuses any other (no SQLITE_ALLOW_URI_AUTHORITY). A Windows drive path
// becomes file:///C:/..., which SQLite opens as C:/...; a UNC path
// (//server/share/...) becomes file:////server/share/..., whose path SQLite
// keeps as //server/share/..., which Windows opens as the share.
func readOnlyStoreURI(slashed string) string {
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return (&url.URL{Scheme: "file", Path: slashed, RawQuery: "mode=ro&_pragma=busy_timeout(100)&_pragma=query_only(1)"}).String()
}
