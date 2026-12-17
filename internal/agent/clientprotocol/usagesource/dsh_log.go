package usagesource

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/klauspost/compress/zstd"

	"github.com/sortie-ai/sortie/internal/agent/agentcore"
	"github.com/sortie-ai/sortie/internal/agent/usage"
	"github.com/sortie-ai/sortie/internal/domain"
)

const (
	// dshHomeVar names the environment variable that relocates the runtime home.
	dshHomeVar = "DSH_HOME"

	// dshFormatVersion is the session-log generation this reader decodes.
	// A header naming any other version is refused before any event is read.
	dshFormatVersion = 4

	// dshFlushAttempts is how many times a log is read while its last line is
	// still incomplete. The pause between reads is short: the writer is the
	// process that just exited, or a flush racing this read.
	dshFlushAttempts = 4
	dshFlushPause    = 25 * time.Millisecond
)

// dshRecords is the session log: one JSONL row per event, under the sessions
// directory of the runtime home. Cache reads sit outside input. Reasoning sits
// inside output. Sub-agent logs whose header names this session as their
// parent are part of the same figure. A US-dollar cost on a usage record is
// that request's reported amount, and a record that names no cost leaves the
// amount unknown. The log is read again after the process exits, because the
// runtime flushes its last request as it exits.
var dshRecords = usage.Source{
	Category: usage.SourceJournal,
	Strategy: usage.StrategyRecords,
	Spend: usage.SpendDeclaration{
		Shape:             usage.SpendPerRequest,
		CacheInInput:      false,
		ReasoningInOutput: true,
		ServedModel:       true,
		Amounts: []usage.AmountDeclaration{{
			Unit:  domain.UnitUSD,
			Shape: usage.AmountPerRequest,
		}},
	},
	WrittenAtTurnEnd: true,
}

// ErrUnknownSessionFormat is returned when a session log's header names a
// format this reader does not decode, or the log is not a session log at all.
// The read settles no figure.
var ErrUnknownSessionFormat = errors.New("session log format is not supported")

var (
	dshLogName   = regexp.MustCompile(`^session(?:\.v([1-9][0-9]*))?\.jsonl(\.zstd)?$`)
	zstdMagic    = []byte{0x28, 0xB5, 0x2F, 0xFD}
	errLogTooBig = errors.New("session log exceeds the read cap")
	errLogTorn   = errors.New("session log could not be decoded")
)

// dshReadRecords reads the spend records of the session from its log on the
// runtime's host, and the logs of sub-agent sessions whose header names this
// session as their parent, recursively. A missing root log returns no records
// and no error. A root log whose format version is not the one this reader
// decodes returns [ErrUnknownSessionFormat] and no records. A catalogued
// sub-agent log that cannot be read is an identity with no counts, so the
// figure stays a lower bound.
func dshReadRecords(ctx context.Context, rt PullRuntime) (Records, error) {
	id := rt.SessionID()
	index, err := dshIndexSessions(ctx, rt)
	if err != nil {
		return Records{}, err
	}
	if _, ambiguous := index.ambiguous[id]; ambiguous {
		return Records{}, fmt.Errorf("session log matched more than one directory: %w", ErrUnknownSessionFormat)
	}
	root, ok := index.byID[id]
	if !ok || index.blocked(id) {
		raw, found, openErr := dshOpenSession(ctx, rt, id)
		if openErr != nil || !found {
			return Records{}, openErr
		}
		root, err = dshParseSession(raw)
		if err != nil {
			return Records{}, err
		}
		if root.empty {
			return Records{}, nil
		}
		if root.id != id {
			return Records{}, errors.New("session log header names another session")
		}
	}
	return Records{Spend: dshAssemble(ctx, rt, id, root, &index)}, nil
}

// dshOpenSession reads the current log of one session. found is false when
// the session has no log. Two encodings of one generation, or the same
// session id under two project directories, are refused.
func dshOpenSession(ctx context.Context, rt PullRuntime, id string) ([]byte, bool, error) {
	encoded, err := dshEncodeSegment(id)
	if err != nil {
		return nil, false, err
	}
	if !agentcore.ValidPathSegment(encoded) {
		return nil, false, errors.New("session id is not a safe path segment")
	}
	matches, err := rt.MatchHomeFiles(ctx, dshLogPattern(encoded))
	if err != nil {
		return nil, false, err
	}
	path, err := dshSelectLog(matches)
	if err != nil || path.HomeVar == "" {
		return nil, false, err
	}
	raw, err := dshReadLog(ctx, rt, path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return raw, true, nil
}

// dshReadLog reads path, and reads it again while the decoded text still ends
// mid-line. The last attempt is returned either way; a torn trailing line is
// dropped by the parser.
func dshReadLog(ctx context.Context, rt PullRuntime, path agentcore.RuntimePath) ([]byte, error) {
	var raw []byte
	var err error
	for attempt := range dshFlushAttempts {
		raw, err = rt.ReadHomeFile(ctx, path, usage.MaxRecordsBytes)
		if err != nil || attempt+1 == dshFlushAttempts || dshLogSettled(raw) {
			return raw, err
		}
		if err := dshPause(ctx, dshFlushPause); err != nil {
			return raw, nil
		}
	}
	return raw, err
}

// dshLogSettled reports whether raw's decoded text ends on a record boundary.
// A decode failure is settled: reading the same bytes again will not repair it.
func dshLogSettled(raw []byte) bool {
	plain, err := dshPlaintext(raw)
	if err != nil {
		return true
	}
	return len(plain) == 0 || bytes.HasSuffix(plain, []byte("\n"))
}

func dshPause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func dshLogPattern(encodedSessionID string) agentcore.RuntimePath {
	return agentcore.RuntimePath{
		HomeVar:     dshHomeVar,
		HomeDefault: []string{".dsh"},
		Segments:    []string{"sessions", "*", encodedSessionID, "session*.jsonl*"},
	}
}

func dshAllLogsPattern() agentcore.RuntimePath {
	return agentcore.RuntimePath{
		HomeVar:     dshHomeVar,
		HomeDefault: []string{".dsh"},
		Segments:    []string{"sessions", "*", "*", "session*.jsonl*"},
	}
}

// dshEncodeSegment encodes a session id the way the runtime encodes one path
// segment: ASCII letters, digits, and . _ - stay literal, and every other
// UTF-16 code unit, including ~, becomes ~XXXX. "." and ".." are encoded so
// they cannot be the directory itself.
func dshEncodeSegment(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("session id is empty")
	}
	if raw == "." {
		return "~002E", nil
	}
	if raw == ".." {
		return "~002E~002E", nil
	}
	var b strings.Builder
	for _, unit := range utf16.Encode([]rune(raw)) {
		if unit < 128 {
			ch := byte(unit)
			if ch != '~' && dshSafeSegmentByte(ch) {
				b.WriteByte(ch)
				continue
			}
		}
		fmt.Fprintf(&b, "~%04X", unit)
	}
	return b.String(), nil
}

func dshSafeSegmentByte(ch byte) bool {
	return ch == '.' || ch == '_' || ch == '-' ||
		(ch >= '0' && ch <= '9') ||
		(ch >= 'A' && ch <= 'Z') ||
		(ch >= 'a' && ch <= 'z')
}

type dshLogFile struct {
	path    agentcore.RuntimePath
	version int
}

// dshSelectLog picks the highest generation of one session directory. Two
// encodings of that generation, or the same session id under two project
// directories, are refused: either one could be the log, and reading both
// would count a request twice.
func dshSelectLog(matches []agentcore.RuntimePath) (agentcore.RuntimePath, error) {
	var chosen dshLogFile
	parents := map[string]struct{}{}
	found := false
	for _, match := range matches {
		name := match.Segments[len(match.Segments)-1]
		version, ok := dshLogVersion(name)
		if !ok {
			continue
		}
		parents[strings.Join(match.Segments[:len(match.Segments)-1], "/")] = struct{}{}
		if !found || version > chosen.version {
			chosen = dshLogFile{path: match, version: version}
			found = true
			continue
		}
		if version == chosen.version {
			return agentcore.RuntimePath{}, fmt.Errorf("session log has two encodings of one generation: %w", ErrUnknownSessionFormat)
		}
	}
	if len(parents) > 1 {
		return agentcore.RuntimePath{}, fmt.Errorf("session log matched more than one directory: %w", ErrUnknownSessionFormat)
	}
	if !found {
		return agentcore.RuntimePath{}, nil
	}
	return chosen.path, nil
}

func dshLogVersion(name string) (int, bool) {
	m := dshLogName.FindStringSubmatch(name)
	if m == nil {
		return 0, false
	}
	if m[1] == "" {
		return 0, true
	}
	version, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	return version, true
}

// dshSession is one decoded session log.
type dshSession struct {
	empty   bool
	id      string
	parent  string
	catalog []string
	events  []dshEvent
}

// dshEvent is one log row that carries spend, with the envelope time and seq
// the rows of several sessions are ordered by.
type dshEvent struct {
	at       int64
	seq      int64
	readings []usage.SpendReading
}

// dshParseSession decodes one session log. empty is set when the file has no
// complete record to refuse. A torn final record is dropped.
func dshParseSession(raw []byte) (dshSession, error) {
	plain, err := dshPlaintext(raw)
	if err != nil {
		return dshSession{}, err
	}
	if len(plain) == 0 {
		return dshSession{empty: true}, nil
	}
	if !bytes.HasSuffix(plain, []byte("\n")) {
		if i := bytes.LastIndexByte(plain, '\n'); i >= 0 {
			plain = plain[:i+1]
		} else {
			return dshSession{}, fmt.Errorf("session log has no complete record: %w", ErrUnknownSessionFormat)
		}
	}
	lines := bytes.Split(plain, []byte("\n"))
	lines = lines[:len(lines)-1]
	if len(lines) == 0 {
		return dshSession{empty: true}, nil
	}
	session, err := dshHeader(lines[0])
	if err != nil {
		return dshSession{}, err
	}
	for i, line := range lines[1:] {
		session.observe(i+2, line)
	}
	return session, nil
}

func (s *dshSession) observe(lineNo int, line []byte) {
	members, ok := jsonObject(line)
	if ok {
		if kind, _ := jsonString(members["type"]); kind == "subagent/catalog" {
			if data, dataOK := jsonObject(members["data"]); dataOK {
				if id, idOK := jsonString(data["childId"]); idOK {
					s.catalog = dshAppendID(s.catalog, id)
				}
			}
			return
		}
	}
	readings := dshEventReadings(lineNo, line)
	if len(readings) == 0 {
		return
	}
	seq := int64(lineNo)
	var at int64
	if ok {
		if n, seqOK := dshInteger(members["seq"]); seqOK && n >= 0 {
			seq = n
		}
		at, _ = dshInteger(members["time"])
	}
	s.events = append(s.events, dshEvent{at: at, seq: seq, readings: readings})
}

func dshAppendID(ids []string, id string) []string {
	if id == "" || slices.Contains(ids, id) {
		return ids
	}
	return append(ids, id)
}

func dshPlaintext(raw []byte) ([]byte, error) {
	if !bytes.HasPrefix(raw, zstdMagic) {
		return raw, nil
	}
	reader, err := zstd.NewReader(bytes.NewReader(raw), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, fmt.Errorf("session log could not be decoded: %w", ErrUnknownSessionFormat)
	}
	defer reader.Close()
	var buf bytes.Buffer
	limited := &dshCap{w: &buf, max: usage.MaxRecordsBytes}
	_, copyErr := io.Copy(limited, reader)
	switch {
	case errors.Is(copyErr, errLogTooBig), buf.Len() > usage.MaxRecordsBytes:
		return nil, errLogTooBig
	case copyErr != nil && buf.Len() == 0:
		return nil, fmt.Errorf("%w: %w", errLogTorn, ErrUnknownSessionFormat)
	}
	return buf.Bytes(), nil
}

type dshCap struct {
	w   *bytes.Buffer
	max int
}

func (c *dshCap) Write(p []byte) (int, error) {
	if c.w.Len() >= c.max {
		return 0, errLogTooBig
	}
	room := c.max - c.w.Len()
	if len(p) > room {
		c.w.Write(p[:room])
		return len(p), errLogTooBig
	}
	c.w.Write(p)
	return len(p), nil
}

func dshHeader(line []byte) (dshSession, error) {
	members, ok := jsonObject(line)
	if !ok {
		return dshSession{}, fmt.Errorf("session log header is not an object: %w", ErrUnknownSessionFormat)
	}
	kind, _ := jsonString(members["type"])
	if kind != "session" {
		return dshSession{}, fmt.Errorf("session log header is not a session record: %w", ErrUnknownSessionFormat)
	}
	version, ok := dshInteger(members["version"])
	if !ok {
		return dshSession{}, fmt.Errorf("session log header version is not an integer: %w", ErrUnknownSessionFormat)
	}
	if version != dshFormatVersion {
		return dshSession{}, fmt.Errorf("session log format version %d: %w", version, ErrUnknownSessionFormat)
	}
	id, ok := jsonString(members["id"])
	if !ok || id == "" {
		return dshSession{}, errors.New("session log header names no session")
	}
	parent, _ := jsonString(members["parentSession"])
	return dshSession{id: id, parent: parent}, nil
}

func dshEventReadings(lineNo int, line []byte) []usage.SpendReading {
	members, ok := jsonObject(line)
	if !ok {
		return []usage.SpendReading{{Identity: fmt.Sprintf("unreadable-%d", lineNo)}}
	}
	kind, _ := jsonString(members["type"])
	seq, seqOK := dshInteger(members["seq"])
	identity := fmt.Sprintf("unreadable-%d", lineNo)
	if seqOK && seq >= 0 {
		identity = strconv.FormatInt(seq, 10)
	}
	data, ok := jsonObject(members["data"])
	if !ok {
		if kind == "assistant/message" || kind == "assistant/attempt" {
			return []usage.SpendReading{{Identity: identity}}
		}
		return nil
	}
	switch kind {
	case "assistant/message":
		return dshMessageReadings(identity, data)
	case "assistant/attempt":
		return dshAttemptReadings(identity, data)
	default:
		return nil
	}
}

func dshMessageReadings(identity string, data map[string]json.RawMessage) []usage.SpendReading {
	raw, present := data["usage"]
	if !present {
		return nil
	}
	return dshKeep(dshUsageReading(identity, dshModel(data), raw, data))
}

func dshAttemptReadings(identity string, data map[string]json.RawMessage) []usage.SpendReading {
	if raw, present := data["usage"]; present {
		return dshKeep(dshUsageReading(identity, dshModel(data), raw, data))
	}
	usages, ok := dshStreamUsages(data["stream"])
	if !ok {
		return []usage.SpendReading{{Identity: identity}}
	}
	model := dshModel(data)
	if len(usages) == 1 {
		return dshKeep(dshUsageReading(identity, model, usages[0], data))
	}
	// A cost stored once on the attempt is the request's cost. Chunks carry
	// only a cost written on the chunk itself, so one response cost is not
	// added once per chunk.
	var readings []usage.SpendReading
	for i, raw := range usages {
		readings = append(readings, dshKeep(dshUsageReading(identity+"#"+strconv.Itoa(i), model, raw, nil))...)
	}
	return readings
}

func dshKeep(reading usage.SpendReading) []usage.SpendReading {
	if reading.Identity == "" {
		return nil
	}
	return []usage.SpendReading{reading}
}

func dshStreamUsages(raw json.RawMessage) ([]json.RawMessage, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, true
	}
	if raw[0] != '[' {
		return nil, false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	var found []json.RawMessage
	for _, item := range items {
		obj, ok := jsonObject(item)
		if !ok {
			continue
		}
		kind, _ := jsonString(obj["type"])
		switch kind {
		case "usage":
			found = append(found, obj["usage"])
		case "chunk":
			chunk, ok := jsonObject(obj["chunk"])
			if !ok {
				continue
			}
			if chunkKind, _ := jsonString(chunk["type"]); chunkKind == "usage" {
				found = append(found, chunk["usage"])
			}
		}
	}
	return found, true
}

func dshModel(data map[string]json.RawMessage) string {
	message, ok := jsonObject(data["message"])
	if !ok {
		return ""
	}
	source, ok := jsonObject(message["source"])
	if !ok {
		return ""
	}
	model, _ := jsonString(source["model"])
	return model
}

// dshUsageReading maps one usage object. inputTokens is uncached input.
// cacheReadTokens is cache-hit input and is added to input by the ledger.
// An absent cache counter is zero. A present counter that is not an integer,
// or a usage value that is not an object, is an unknown reading.
func dshUsageReading(identity, model string, raw json.RawMessage, data map[string]json.RawMessage) usage.SpendReading {
	unknown := usage.SpendReading{Identity: identity, Model: model}
	members, ok := jsonObject(raw)
	if !ok {
		return unknown
	}
	input, inputOK := dshCount(members["inputTokens"])
	output, outputOK := dshCount(members["outputTokens"])
	cacheRead, cacheReadOK := dshOptionalCount(members["cacheReadTokens"])
	cacheWrite, cacheWriteOK := dshOptionalCount(members["cacheWriteTokens"])
	if !inputOK || !outputOK || !cacheReadOK || !cacheWriteOK {
		return unknown
	}
	if *input == 0 && *output == 0 && *cacheRead == 0 && *cacheWrite == 0 {
		return usage.SpendReading{}
	}
	return usage.SpendReading{
		Input:      input,
		Output:     output,
		CacheRead:  cacheRead,
		CacheWrite: cacheWrite,
		Identity:   identity,
		Model:      model,
		Amounts:    []usage.AmountReading{{Amount: dshReportedCost(members, data)}},
	}
}

// dshReportedCost reads a host-reported US-dollar cost. usage.cost wins: a
// JSON number, or an object whose total is the provider's charge.
// totalFromProvider false is an estimate and is not a reported cost. When
// usage.cost carries neither, the cost stored on the provider response
// (data.response.usage.cost) is that request's charge. data nil reads only
// the usage object.
func dshReportedCost(usage, data map[string]json.RawMessage) *float64 {
	if cost := dshCostMember(usage["cost"]); cost != nil {
		return cost
	}
	response, ok := jsonObject(data["response"])
	if !ok {
		return nil
	}
	nested, ok := jsonObject(response["usage"])
	if !ok {
		return nil
	}
	return dshCostMember(nested["cost"])
}

// dshCostMember reads a cost that is either a non-negative number or an
// object with a total. An object that says the total is not the provider's
// charge returns nil.
func dshCostMember(raw json.RawMessage) *float64 {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '{' {
		obj, ok := jsonObject(trimmed)
		if !ok {
			return nil
		}
		if flag, present := obj["totalFromProvider"]; present {
			var fromProvider bool
			if json.Unmarshal(flag, &fromProvider) != nil || !fromProvider {
				return nil
			}
		}
		return dshNonNegative(obj["total"])
	}
	return dshNonNegative(trimmed)
}

func dshNonNegative(raw json.RawMessage) *float64 {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var amount float64
	if json.Unmarshal(trimmed, &amount) != nil || math.IsNaN(amount) || math.IsInf(amount, 0) || amount < 0 {
		return nil
	}
	return &amount
}

// dshCount reads a required non-negative integer. Absent, null, fractional,
// and negative values are unknown.
func dshCount(raw json.RawMessage) (*int64, bool) {
	n, ok := dshInteger(raw)
	if !ok || n < 0 {
		return nil, false
	}
	return &n, true
}

// dshOptionalCount reads a counter the log omits when it is zero.
func dshOptionalCount(raw json.RawMessage) (*int64, bool) {
	if len(raw) == 0 {
		var zero int64
		return &zero, true
	}
	return dshCount(raw)
}

func dshInteger(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 || raw[0] == '"' {
		return 0, false
	}
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// dshIndex is every session log under the runtime home, keyed by the id in
// its header. scanFailed means the directory listing failed and catalogued
// children are loaded one by one instead. ambiguous and unreadable ids are
// not safe to count.
type dshIndex struct {
	byID       map[string]dshSession
	byParent   map[string][]string
	ambiguous  map[string]struct{}
	unreadable map[string]struct{}
	scanFailed bool
}

func dshIndexSessions(ctx context.Context, rt PullRuntime) (dshIndex, error) {
	index := dshIndex{
		byID:       map[string]dshSession{},
		byParent:   map[string][]string{},
		ambiguous:  map[string]struct{}{},
		unreadable: map[string]struct{}{},
	}
	if err := ctx.Err(); err != nil {
		return dshIndex{}, err
	}
	matches, err := rt.MatchHomeFiles(ctx, dshAllLogsPattern())
	if err != nil {
		index.scanFailed = true
		return index, nil
	}
	groups := map[string][]agentcore.RuntimePath{}
	var keys []string
	for _, match := range matches {
		if len(match.Segments) < 2 {
			continue
		}
		key := strings.Join(match.Segments[:len(match.Segments)-1], "/")
		if _, ok := groups[key]; !ok {
			keys = append(keys, key)
		}
		groups[key] = append(groups[key], match)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return dshIndex{}, err
		}
		path, err := dshSelectLog(groups[key])
		if err != nil {
			if encoded := dshDirName(key); encoded != "" {
				index.unreadable[encoded] = struct{}{}
			}
			continue
		}
		if path.HomeVar == "" {
			continue
		}
		raw, err := dshReadLog(ctx, rt, path)
		if err != nil {
			if ctx.Err() != nil {
				return dshIndex{}, ctx.Err()
			}
			continue
		}
		session, err := dshParseSession(raw)
		if err != nil || session.empty || session.id == "" {
			continue
		}
		if _, dup := index.ambiguous[session.id]; dup {
			continue
		}
		if _, dup := index.byID[session.id]; dup {
			delete(index.byID, session.id)
			index.ambiguous[session.id] = struct{}{}
			index.dropChild(session.id)
			continue
		}
		index.byID[session.id] = session
		if session.parent != "" {
			index.byParent[session.parent] = append(index.byParent[session.parent], session.id)
		}
	}
	return index, nil
}

func dshDirName(key string) string {
	if i := strings.LastIndex(key, "/"); i >= 0 {
		return key[i+1:]
	}
	return key
}

func (index *dshIndex) dropChild(id string) {
	for parent, kids := range index.byParent {
		index.byParent[parent] = slices.DeleteFunc(kids, func(kid string) bool { return kid == id })
	}
}

// lookup returns the log of id. A scan that failed loads that one log on
// demand. An ambiguous or unreadable log is not returned.
func (index *dshIndex) lookup(ctx context.Context, rt PullRuntime, id string) (dshSession, bool) {
	if index.blocked(id) {
		return dshSession{}, false
	}
	if session, ok := index.byID[id]; ok {
		return session, true
	}
	if !index.scanFailed {
		return dshSession{}, false
	}
	raw, found, err := dshOpenSession(ctx, rt, id)
	if err != nil || !found {
		return dshSession{}, false
	}
	session, err := dshParseSession(raw)
	if err != nil || session.empty || session.id != id {
		return dshSession{}, false
	}
	index.byID[id] = session
	return session, true
}

func (index *dshIndex) blocked(id string) bool {
	if _, ok := index.ambiguous[id]; ok {
		return true
	}
	encoded, err := dshEncodeSegment(id)
	if err != nil {
		return true
	}
	_, bad := index.unreadable[encoded]
	return bad
}

type dshTimed struct {
	at      int64
	seq     int64
	sub     int
	session string
	reading usage.SpendReading
}

// dshAssemble unions the root log with descendant logs. Descendants are the
// catalogued child ids and the logs whose header parentSession names a
// session already in the figure. Readings are ordered by event time so a
// record appended to a log sorts after records an earlier read already
// counted. A catalogued child that cannot be read is an identity with no
// counts, placed last so the records before it still count.
func dshAssemble(ctx context.Context, rt PullRuntime, rootID string, root dshSession, index *dshIndex) []usage.SpendReading {
	type node struct {
		id      string
		session dshSession
	}
	order := []node{{id: rootID, session: root}}
	seen := map[string]struct{}{rootID: {}}
	var missing []string
	for i := 0; i < len(order); i++ {
		current := order[i]
		for _, cid := range dshChildIDs(current.session.catalog, index.byParent[current.id]) {
			if cid == "" || cid == current.id {
				continue
			}
			if _, ok := seen[cid]; ok {
				continue
			}
			child, ok := index.lookup(ctx, rt, cid)
			if ok && child.parent == current.id && child.id == cid {
				seen[cid] = struct{}{}
				order = append(order, node{id: cid, session: child})
				continue
			}
			if slices.Contains(current.session.catalog, cid) || index.blocked(cid) {
				missing = dshAppendID(missing, cid)
			}
		}
	}

	var timed []dshTimed
	for _, current := range order {
		prefix := ""
		if current.id != rootID {
			prefix = current.id + "/"
		}
		for _, ev := range current.session.events {
			for sub, reading := range ev.readings {
				if prefix != "" && reading.Identity != "" {
					reading.Identity = prefix + reading.Identity
				}
				timed = append(timed, dshTimed{at: ev.at, seq: ev.seq, sub: sub, session: current.id, reading: reading})
			}
		}
	}
	slices.SortStableFunc(timed, func(a, b dshTimed) int {
		return cmp.Or(
			cmp.Compare(a.at, b.at),
			cmp.Compare(a.session, b.session),
			cmp.Compare(a.seq, b.seq),
			cmp.Compare(a.sub, b.sub),
		)
	})
	out := make([]usage.SpendReading, 0, len(timed)+len(missing))
	for _, ev := range timed {
		out = append(out, ev.reading)
	}
	for _, id := range missing {
		if _, ok := seen[id]; ok {
			continue
		}
		out = append(out, usage.SpendReading{Identity: "missing-subagent:" + id})
	}
	return out
}

// dshChildIDs lists catalogued children first, then children found only by a
// header parentSession, without repeating an id.
func dshChildIDs(catalog, scanned []string) []string {
	ids := slices.Clone(catalog)
	extra := slices.Clone(scanned)
	slices.Sort(extra)
	for _, id := range extra {
		ids = dshAppendID(ids, id)
	}
	return ids
}
