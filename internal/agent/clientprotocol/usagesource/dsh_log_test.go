package usagesource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/sortie-ai/sortie/internal/agent/agentcore"
	"github.com/sortie-ai/sortie/internal/agent/usage"
	"github.com/sortie-ai/sortie/internal/domain"
)

const dshTestSession = "11111111-1111-4111-8111-111111111111"

// dshParseLog decodes one session log into spend readings in file order.
// A torn final record is dropped. A header whose version is not
// dshFormatVersion returns ErrUnknownSessionFormat and no readings. A
// header that names another session returns an error and no readings.
func dshParseLog(sessionID string, raw []byte) ([]usage.SpendReading, error) {
	session, err := dshParseSession(raw)
	if err != nil || session.empty {
		return nil, err
	}
	if session.id != sessionID {
		return nil, errors.New("session log header names another session")
	}
	var out []usage.SpendReading
	for _, ev := range session.events {
		out = append(out, ev.readings...)
	}
	return out, nil
}

func TestDshEncodeSegment(t *testing.T) {
	t.Parallel()

	tests := []struct {
		raw  string
		want string
	}{
		{dshTestSession, dshTestSession},
		{".", "~002E"},
		{"..", "~002E~002E"},
		{"a/b", "a~002Fb"},
		{"~", "~007E"},
	}
	for _, tt := range tests {
		got, err := dshEncodeSegment(tt.raw)
		if err != nil {
			t.Fatalf("dshEncodeSegment(%q) error = %v", tt.raw, err)
		}
		if got != tt.want {
			t.Errorf("dshEncodeSegment(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
	if _, err := dshEncodeSegment(""); err == nil {
		t.Error("dshEncodeSegment(empty) error = nil, want an error")
	}
}

func TestDshParseLog(t *testing.T) {
	t.Parallel()

	plain := dshSampleLog()
	zstdLog := dshCompress(t, plain)
	tornFrame := append(append([]byte{}, zstdLog...), 0x01, 0x02, 0x03)

	tests := []struct {
		name    string
		raw     []byte
		want    []usage.SpendReading
		wantErr error
	}{
		{name: "plain", raw: plain, want: dshSampleReadings()},
		{name: "zstd", raw: zstdLog, want: dshSampleReadings()},
		{name: "torn zstd frame keeps the decoded prefix", raw: tornFrame, want: dshSampleReadings()},
		{name: "unknown version", raw: dshHeaderLog(5, ""), wantErr: ErrUnknownSessionFormat},
		{name: "unknown version inside zstd", raw: dshCompress(t, dshHeaderLog(7, "")), wantErr: ErrUnknownSessionFormat},
		{name: "partial trailing record", raw: append(plain, []byte(`{"type":"assistant/message","seq":9,"data":{"usage":{"inputTokens":1`)...), want: dshSampleReadings()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := dshParseLog(dshTestSession, tt.raw)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("dshParseLog() error = %v, want %v", err, tt.wantErr)
				}
				if len(got) != 0 {
					t.Fatalf("dshParseLog() readings = %+v, want none", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("dshParseLog() error = %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("dshParseLog() readings = %+v, want %+v", got, tt.want)
			}
			for i := range tt.want {
				if !dshReadingEqual(got[i], tt.want[i]) {
					t.Errorf("reading %d = %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestDshReadRecordsFindsTheSessionLog(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "--clone--", dshTestSession)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.v3.jsonl"), dshHeaderLog(3, `{"type":"assistant/message","seq":1,"data":{"usage":{"inputTokens":999,"outputTokens":999}}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.v4.jsonl.zstd"), dshCompress(t, dshSampleLog()), 0o644); err != nil {
		t.Fatal(err)
	}
	storage := filepath.Join(home, "storages", "sessions.jsonl")
	if err := os.MkdirAll(filepath.Dir(storage), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(storage, dshHeaderLog(4, `{"type":"assistant/message","seq":1,"data":{"usage":{"inputTokens":1,"outputTokens":1}}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := dshReadRecords(context.Background(), homeRuntime{id: dshTestSession, home: home})
	if err != nil {
		t.Fatalf("dshReadRecords() error = %v", err)
	}
	want := dshSampleReadings()
	if len(got.Spend) != len(want) {
		t.Fatalf("dshReadRecords() = %+v, want %+v", got.Spend, want)
	}
	for i := range want {
		if !dshReadingEqual(got.Spend[i], want[i]) {
			t.Errorf("reading %d = %+v, want %+v", i, got.Spend[i], want[i])
		}
	}
}

func TestDshReadRecordsRefusesTwoEncodings(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "--clone--", dshTestSession)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := dshSampleLog()
	if err := os.WriteFile(filepath.Join(dir, "session.v4.jsonl"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.v4.jsonl.zstd"), dshCompress(t, body), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := dshReadRecords(context.Background(), homeRuntime{id: dshTestSession, home: home})
	if !errors.Is(err, ErrUnknownSessionFormat) {
		t.Fatalf("dshReadRecords() error = %v, want %v", err, ErrUnknownSessionFormat)
	}
}

func TestDshReadRecordsMissingLog(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "profiles"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "storages"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := dshReadRecords(context.Background(), homeRuntime{id: dshTestSession, home: home})
	if err != nil || len(got.Spend) != 0 {
		t.Fatalf("dshReadRecords() = %+v, %v, want no records", got.Spend, err)
	}
}

func TestDshDeclarationIsSelectedByHandshakeName(t *testing.T) {
	t.Parallel()

	declaration, err := Declarations.Get(DeepSeekHarnessName)
	if err != nil {
		t.Fatalf("Declarations.Get(%q) error = %v", DeepSeekHarnessName, err)
	}
	if declaration.Launches == nil || !declaration.Launches(agentcore.LaunchTarget{Command: "dsh", Args: []string{"--profile", "acp"}}) {
		t.Error("Launches(dsh --profile acp) = false, want true")
	}
	if declaration.PromptSpend != nil && declaration.PromptSpend(json.RawMessage(`{"stopReason":"end_turn"}`)) != nil {
		t.Error("PromptSpend(result) is non-nil, want nil")
	}
	if declaration.Records.Spend.Shape != usage.SpendPerRequest || declaration.Records.Spend.CacheInInput || !declaration.Records.Spend.ReasoningInOutput || !declaration.Records.Spend.ServedModel {
		t.Errorf("records spend = %+v, want per-request, cache outside input, reasoning inside output, served model", declaration.Records.Spend)
	}
	if !declaration.RereadAfterExit {
		t.Error("RereadAfterExit = false, want true")
	}
	amounts := declaration.Records.Spend.Amounts
	if len(amounts) != 1 || amounts[0].Unit != domain.UnitUSD || amounts[0].Shape != usage.AmountPerRequest {
		t.Errorf("records amounts = %+v, want one USD amount per request", amounts)
	}
}

func dshSampleReadings() []usage.SpendReading {
	return []usage.SpendReading{
		{
			Input: new(int64(10)), Output: new(int64(4)), CacheRead: new(int64(100)), CacheWrite: new(int64(0)),
			Identity: "1", Model: "deepseek/deepseek-v4.1-flash",
			Amounts: []usage.AmountReading{{}},
		},
		{
			Input: new(int64(3)), Output: new(int64(1)), CacheRead: new(int64(0)), CacheWrite: new(int64(0)),
			Identity: "2",
			Amounts:  []usage.AmountReading{{}},
		},
	}
}

func dshReadingEqual(got, want usage.SpendReading) bool {
	return dshSameCount(got.Input, want.Input) && dshSameCount(got.Output, want.Output) &&
		dshSameCount(got.CacheRead, want.CacheRead) && dshSameCount(got.CacheWrite, want.CacheWrite) &&
		got.Identity == want.Identity && got.Model == want.Model && dshSameAmounts(got.Amounts, want.Amounts)
}

func dshSameAmounts(got, want []usage.AmountReading) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i].Unit != want[i].Unit || !dshSameCost(got[i].Amount, want[i].Amount) {
			return false
		}
	}
	return true
}

func dshSameCost(got, want *float64) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return *got == *want
}

func dshSameCount(got, want *int64) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return *got == *want
}

func dshSampleLog() []byte {
	return dshHeaderLog(dshFormatVersion, strings.Join([]string{
		`{"type":"assistant/message","seq":1,"time":2,"data":{"turn":1,"step":1,"message":{"source":{"kind":"model","provider":"openrouter","model":"deepseek/deepseek-v4.1-flash"}},"stream":[{"type":"chunk","chunk":{"type":"usage","usage":{"inputTokens":10,"outputTokens":4,"cacheReadTokens":100}}}],"usage":{"inputTokens":10,"outputTokens":4,"cacheReadTokens":100,"reasoningTokens":1}},"surfaceOp":"append"}`,
		`{"type":"assistant/attempt","seq":2,"time":3,"data":{"turn":1,"step":2,"stream":[{"type":"chunk","chunk":{"type":"usage","usage":{"inputTokens":3,"outputTokens":1}}}]}}`,
	}, "\n")+"\n")
}

func dshHeaderLog(version int, events string) []byte {
	header := `{"type":"session","version":` + strconv.Itoa(version) + `,"id":"` + dshTestSession + `","createdAt":1,"isSeeded":false,"delegationDepth":0}` + "\n"
	if events == "" {
		return []byte(header)
	}
	return []byte(header + events)
}

func dshCompress(t *testing.T, plain []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("zstd.NewWriter() error = %v", err)
	}
	out := enc.EncodeAll(plain, nil)
	if err := enc.Close(); err != nil {
		t.Fatalf("zstd close: %v", err)
	}
	return out
}

type homeRuntime struct {
	id   string
	home string
}

func (h homeRuntime) SessionID() string { return h.id }

func (h homeRuntime) Request(context.Context, string, any) (json.RawMessage, error) {
	return nil, errors.New("not used")
}

func (h homeRuntime) LaunchEnv(string) (string, bool) { return "", false }

func (h homeRuntime) ReadHomeFile(ctx context.Context, path agentcore.RuntimePath, limit int64) ([]byte, error) {
	return (agentcore.LaunchTarget{}).ReadRuntimeFile(ctx, []string{"DSH_HOME=" + h.home}, path, limit)
}

func (h homeRuntime) ScanHomeFile(context.Context, agentcore.RuntimePath, int64, int64, func([]byte) error) error {
	return errors.New("not used")
}

func (h homeRuntime) MatchHomeFiles(ctx context.Context, pattern agentcore.RuntimePath) ([]agentcore.RuntimePath, error) {
	return (agentcore.LaunchTarget{}).MatchRuntimeFiles(ctx, []string{"DSH_HOME=" + h.home}, pattern)
}

func (h homeRuntime) RemoteHost() bool { return false }

func (h homeRuntime) CommandWords() []string { return nil }

func (h homeRuntime) RunHostCommand(context.Context, agentcore.HostCommand) ([]byte, error) {
	return nil, errors.New("not used")
}

func (h homeRuntime) RunHostExchange(context.Context, agentcore.HostCommand, func(io.Writer, io.Reader) error) error {
	return errors.New("not used")
}

const (
	dshChildA       = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa01"
	dshChildG       = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbb02"
	dshChildB       = "cccccccc-cccc-4ccc-8ccc-cccccccccc03"
	dshChildMissing = "dddddddd-dddd-4ddd-8ddd-dddddddddd04"
)

func TestDshReadRecordsCountsSubAgents(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	dshWriteLog(t, home, dshTestSession, dshLog(dshTestSession, "", dshLines(
		dshUsageLine(1, 10, 10, 4),
		dshCatalogLine(2, 11, dshChildA),
		dshUsageLine(3, 30, 3, 1),
	)))
	dshWriteLog(t, home, dshChildA, dshLog(dshChildA, dshTestSession, dshLines(
		dshCatalogLine(1, 12, dshChildG),
		dshUsageLine(2, 20, 7, 2),
	)))
	dshWriteLog(t, home, dshChildG, dshLog(dshChildG, dshChildA, dshLines(
		dshUsageLine(1, 15, 1, 1),
	)))
	// Present on disk and named by its header, with no catalog row yet.
	dshWriteLog(t, home, dshChildB, dshLog(dshChildB, dshTestSession, dshLines(
		dshUsageLine(1, 16, 8, 8),
	)))

	got, err := dshReadRecords(context.Background(), homeRuntime{id: dshTestSession, home: home})
	if err != nil {
		t.Fatalf("dshReadRecords() error = %v", err)
	}
	want := []usage.SpendReading{
		dshCounted("1", 10, 4),
		dshCounted(dshChildG+"/1", 1, 1),
		dshCounted(dshChildB+"/1", 8, 8),
		dshCounted(dshChildA+"/2", 7, 2),
		dshCounted("3", 3, 1),
	}
	if len(got.Spend) != len(want) {
		t.Fatalf("dshReadRecords() = %+v, want %+v", got.Spend, want)
	}
	for i := range want {
		if !dshReadingEqual(got.Spend[i], want[i]) {
			t.Errorf("reading %d = %+v, want %+v", i, got.Spend[i], want[i])
		}
	}

	settled := dshSettle(t, got.Spend)
	if !settled.Complete || !settled.Figure {
		t.Errorf("Settle() complete = %v, figure = %v, want both true", settled.Complete, settled.Figure)
	}
	wantUsage := domain.TokenUsage{InputTokens: 29, OutputTokens: 16, TotalTokens: 45}
	if settled.Run != wantUsage {
		t.Errorf("Settle().Run = %+v, want %+v", settled.Run, wantUsage)
	}
}

func TestDshReadRecordsMissingSubAgentIsPartial(t *testing.T) {
	t.Parallel()

	t.Run("no log", func(t *testing.T) {
		t.Parallel()

		home := t.TempDir()
		dshWriteLog(t, home, dshTestSession, dshLog(dshTestSession, "", dshLines(
			dshUsageLine(1, 10, 10, 4),
			dshCatalogLine(2, 11, dshChildMissing),
		)))

		got, err := dshReadRecords(context.Background(), homeRuntime{id: dshTestSession, home: home})
		if err != nil {
			t.Fatalf("dshReadRecords() error = %v", err)
		}
		want := []usage.SpendReading{
			dshCounted("1", 10, 4),
			{Identity: "missing-subagent:" + dshChildMissing},
		}
		if len(got.Spend) != len(want) {
			t.Fatalf("dshReadRecords() = %+v, want %+v", got.Spend, want)
		}
		for i := range want {
			if !dshReadingEqual(got.Spend[i], want[i]) {
				t.Errorf("reading %d = %+v, want %+v", i, got.Spend[i], want[i])
			}
		}
		settled := dshSettle(t, got.Spend)
		if settled.Complete || settled.Run.InputTokens != 10 || settled.Run.OutputTokens != 4 {
			t.Errorf("Settle() = complete %v, run %+v, want a lower bound of the parent tokens", settled.Complete, settled.Run)
		}
	})

	t.Run("header names another parent", func(t *testing.T) {
		t.Parallel()

		home := t.TempDir()
		dshWriteLog(t, home, dshTestSession, dshLog(dshTestSession, "", dshLines(
			dshUsageLine(1, 10, 10, 4),
			dshCatalogLine(2, 11, dshChildA),
		)))
		dshWriteLog(t, home, dshChildA, dshLog(dshChildA, "other-session", dshLines(
			dshUsageLine(1, 12, 99, 99),
		)))

		got, err := dshReadRecords(context.Background(), homeRuntime{id: dshTestSession, home: home})
		if err != nil {
			t.Fatalf("dshReadRecords() error = %v", err)
		}
		if len(got.Spend) != 2 || got.Spend[0].Identity != "1" || got.Spend[1].Identity != "missing-subagent:"+dshChildA {
			t.Fatalf("dshReadRecords() = %+v, want the parent and a missing-subagent marker", got.Spend)
		}
		if got.Spend[0].Input == nil || *got.Spend[0].Input != 10 {
			t.Errorf("parent input = %v, want 10", got.Spend[0].Input)
		}
		settled := dshSettle(t, got.Spend)
		if settled.Complete || settled.Run.InputTokens != 10 {
			t.Errorf("Settle() = complete %v, run %+v, want a lower bound that excludes the other parent's log", settled.Complete, settled.Run)
		}
	})
}

func TestDshReadRecordsRetriesAnIncompleteLastLine(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		home := t.TempDir()
		complete := dshLog(dshTestSession, "", dshLines(
			dshUsageLine(1, 1, 10, 4),
			dshUsageLine(2, 2, 3, 1),
		))
		dshWriteLog(t, home, dshTestSession, bytes.TrimRight(complete, "\n"))
		go func() {
			time.Sleep(time.Millisecond)
			dshWriteLog(t, home, dshTestSession, complete)
		}()

		got, err := dshReadRecords(context.Background(), homeRuntime{id: dshTestSession, home: home})
		if err != nil {
			t.Fatalf("dshReadRecords() error = %v", err)
		}
		if len(got.Spend) != 2 || got.Spend[1].Identity != "2" || got.Spend[1].Input == nil || *got.Spend[1].Input != 3 {
			t.Fatalf("dshReadRecords() = %+v, want the record that landed after the first read", got.Spend)
		}
	})
}

func TestDshReportedCost(t *testing.T) {
	t.Parallel()

	cost := func(v float64) *float64 { return &v }
	tests := []struct {
		name string
		data string
		want *float64
	}{
		{name: "usage.cost number", data: `{"usage":{"inputTokens":2,"outputTokens":1,"cost":1.25}}`, want: cost(1.25)},
		{name: "usage.cost total from the provider", data: `{"usage":{"inputTokens":2,"outputTokens":1,"cost":{"total":0.5,"totalFromProvider":true}}}`, want: cost(0.5)},
		{name: "usage.cost total with no provider flag", data: `{"usage":{"inputTokens":2,"outputTokens":1,"cost":{"total":0.5}}}`, want: cost(0.5)},
		{name: "estimated total is not a reported cost", data: `{"usage":{"inputTokens":2,"outputTokens":1,"cost":{"total":0.5,"totalFromProvider":false}}}`},
		{name: "provider response cost", data: `{"usage":{"inputTokens":2,"outputTokens":1},"response":{"usage":{"cost":2.5}}}`, want: cost(2.5)},
		{name: "usage.cost wins over the response", data: `{"usage":{"inputTokens":2,"outputTokens":1,"cost":1.25},"response":{"usage":{"cost":9}}}`, want: cost(1.25)},
		{name: "negative cost", data: `{"usage":{"inputTokens":2,"outputTokens":1,"cost":-1}}`},
		{name: "absent cost", data: `{"usage":{"inputTokens":2,"outputTokens":1}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			raw := dshHeaderLog(dshFormatVersion, `{"type":"assistant/message","seq":1,"time":1,"data":`+tt.data+"}"+"\n")
			got, err := dshParseLog(dshTestSession, raw)
			if err != nil {
				t.Fatalf("dshParseLog() error = %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("dshParseLog() readings = %+v, want one", got)
			}
			var gotCost *float64
			if len(got[0].Amounts) == 1 {
				gotCost = got[0].Amounts[0].Amount
			} else if len(got[0].Amounts) != 0 {
				t.Fatalf("Amounts = %+v, want one slot", got[0].Amounts)
			}
			if len(got[0].Amounts) != 1 {
				t.Fatalf("Amounts = %+v, want one slot", got[0].Amounts)
			}
			if !dshSameCost(gotCost, tt.want) {
				t.Errorf("cost = %v, want %v", dshCostText(gotCost), dshCostText(tt.want))
			}
		})
	}
}

func dshCostText(v *float64) string {
	if v == nil {
		return "nil"
	}
	return fmt.Sprintf("%v", *v)
}

func dshSettle(t *testing.T, readings []usage.SpendReading) usage.Settlement {
	t.Helper()
	declaration, err := Declarations.Get(DeepSeekHarnessName)
	if err != nil {
		t.Fatalf("Declarations.Get() error = %v", err)
	}
	ledger, err := usage.NewLedger(declaration.Live, declaration.Records)
	if err != nil {
		t.Fatalf("usage.NewLedger() error = %v", err)
	}
	ledger.SessionCreated()
	return ledger.Settle(usage.TurnEnd{Replied: true, ModelReached: true}, nil, usage.RecordsRead{OK: true, Readings: readings})
}

func dshCounted(identity string, input, output int64) usage.SpendReading {
	return usage.SpendReading{
		Input: new(input), Output: new(output), CacheRead: new(int64(0)), CacheWrite: new(int64(0)),
		Identity: identity, Model: "m",
		Amounts: []usage.AmountReading{{}},
	}
}

func dshWriteLog(t *testing.T, home, id string, body []byte) {
	t.Helper()
	dir := filepath.Join(home, "sessions", "proj", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.v4.jsonl"), body, 0o644); err != nil {
		t.Fatal(err)
	}
}

func dshLog(id, parent, events string) []byte {
	extra := ""
	if parent != "" {
		extra = `,"parentSession":"` + parent + `"`
	}
	header := fmt.Sprintf(`{"type":"session","version":4,"id":"%s","createdAt":1,"isSeeded":false,"delegationDepth":0%s}`+"\n", id, extra)
	return []byte(header + events)
}

func dshLines(lines ...string) string {
	return strings.Join(lines, "\n") + "\n"
}

func dshUsageLine(seq int, at int64, input, output int) string {
	usage := fmt.Sprintf(`{"inputTokens":%d,"outputTokens":%d}`, input, output)
	return fmt.Sprintf(`{"type":"assistant/message","seq":%d,"time":%d,"data":{"usage":%s,"message":{"source":{"model":"m"}}}}`, seq, at, usage)
}

func dshCatalogLine(seq int, at int64, child string) string {
	return fmt.Sprintf(`{"type":"subagent/catalog","seq":%d,"time":%d,"data":{"childId":"%s","childCreatedAt":1,"mode":"task","name":"worker"}}`, seq, at, child)
}
