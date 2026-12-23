package clientprotocol

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sortie-ai/sortie/internal/domain"
	"github.com/sortie-ai/sortie/internal/readiness"
	"github.com/sortie-ai/sortie/internal/waittest"
)

func turnOutputMessageLine(sessionID, messageID, text string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%q},"messageId":%q}}}`,
		sessionID, text, messageID)
}

const turnOutputToolCallLines = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-test","update":{"sessionUpdate":"tool_call","toolCallId":"call-1","title":"Read src/main.go","kind":"read","status":"pending","locations":[{"path":"src/main.go","line":1}]}}}` + "\n" +
	`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-test","update":{"sessionUpdate":"tool_call_update","toolCallId":"call-1","status":"completed","title":"Read src/main.go"}}}`

func turnOutputToolLines() []string {
	return strings.Split(turnOutputToolCallLines, "\n")
}

func newTurnOutputSession(t *testing.T) (*sessionState, *outboundReader, *io.PipeWriter) {
	t.Helper()
	state, outPr, inPw := newTestSession(t, domain.AgentConfig{}, clientProtocolMaxLineBytes)
	markSessionKnown(state)
	return state, newOutboundReader(outPr), inPw
}

// syncPumpWithProbe sends a request the pump answers itself, so receiving the
// answer proves every line sent before it was handled.
func syncPumpWithProbe(t *testing.T, out *outboundReader, inPw *io.PipeWriter, id string) {
	t.Helper()
	sendLine(t, inPw, fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"session/output_sync_probe","params":{}}`, id))
	assertRawID(t, out.next(t), fmt.Sprintf("%q", id))
}

func notificationMessages(events []domain.AgentEvent) []string {
	var messages []string
	for _, event := range events {
		if event.Type == domain.EventNotification && event.Message != "" {
			messages = append(messages, event.Message)
		}
	}
	return messages
}

func TestTurnOutputAccumulatesMessageChunks(t *testing.T) {
	t.Parallel()

	state, out, inPw := newTurnOutputSession(t)
	events, result := runLinesTurn(t, state, out, inPw,
		turnOutputMessageLine("sess-test", "message-1", "hello "),
		turnOutputMessageLine("sess-test", "message-1", "brave "),
		turnOutputMessageLine("sess-test", "message-1", "new world"),
	)

	if want := "hello brave new world"; result.Output != want {
		t.Errorf("TurnResult.Output = %q, want %q", result.Output, want)
	}
	coalesced := 0
	for _, message := range notificationMessages(events) {
		if message == "hello brave new world" {
			coalesced++
		}
	}
	if coalesced != 1 {
		t.Errorf("coalesced notification count = %d, want 1; messages = %q", coalesced, notificationMessages(events))
	}
}

func TestTurnOutputIsUntruncatedWhileNotificationsStayTruncated(t *testing.T) {
	t.Parallel()

	full := strings.Repeat("éx", 400)
	runes := []rune(full)
	chunks := []string{string(runes[:300]), string(runes[300:600]), string(runes[600:])}

	state, out, inPw := newTurnOutputSession(t)
	events, result := runLinesTurn(t, state, out, inPw,
		turnOutputMessageLine("sess-test", "message-1", chunks[0]),
		turnOutputMessageLine("sess-test", "message-1", chunks[1]),
		turnOutputMessageLine("sess-test", "message-1", chunks[2]),
	)

	if result.Output != full {
		t.Fatalf("TurnResult.Output runes = %d, want the complete %d runes", utf8.RuneCountInString(result.Output), utf8.RuneCountInString(full))
	}
	if strings.HasSuffix(result.Output, "…") {
		t.Error("TurnResult.Output ends with an ellipsis, want the untruncated text")
	}

	wantNotification := string(runes[:messageTruncateLimit]) + "…"
	found := false
	for _, message := range notificationMessages(events) {
		if got := utf8.RuneCountInString(message); got > messageTruncateLimit+1 {
			t.Errorf("notification message runes = %d, want at most %d", got, messageTruncateLimit+1)
		}
		if message == wantNotification {
			found = true
		}
	}
	if !found {
		t.Errorf("notification messages = %q, want one carrying the 500-rune truncation %q", notificationMessages(events), wantNotification)
	}
}

func TestTurnOutputToolInterleavingAndMultipleMessages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		first string
		want  string
	}{
		{name: "a new message after a tool call is separated by one newline", first: "first part", want: "first part\nsecond part"},
		{name: "a first part already ending in a newline gains no second one", first: "first part\n", want: "first part\nsecond part"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			state, out, inPw := newTurnOutputSession(t)
			lines := []string{turnOutputMessageLine("sess-test", "message-1", tt.first)}
			lines = append(lines, turnOutputToolLines()...)
			lines = append(lines, turnOutputMessageLine("sess-test", "message-2", "second part"))
			_, result := runLinesTurn(t, state, out, inPw, lines...)

			if result.Output != tt.want {
				t.Errorf("TurnResult.Output = %q, want %q", result.Output, tt.want)
			}
		})
	}
}

func TestTurnOutputExcludesThoughtAndUserChunks(t *testing.T) {
	t.Parallel()

	state, out, inPw := newTurnOutputSession(t)
	_, result := runLinesTurn(t, state, out, inPw,
		fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-test","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":%q}}}}`, "private reasoning"),
		turnOutputMessageLine("sess-test", "message-1", "visible "),
		fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-test","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":%q}}}}`, "more reasoning"),
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-test","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"the prompt echoed back"}}}}`,
		turnOutputMessageLine("sess-test", "message-1", "answer"),
	)

	if want := "visible answer"; result.Output != want {
		t.Errorf("TurnResult.Output = %q, want %q", result.Output, want)
	}
}

func TestTurnOutputResetsBetweenTurns(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		second    string
		wantFirst string
		want      string
	}{
		{name: "the second turn holds only its own text", second: "second answer", wantFirst: "first answer", want: "second answer"},
		{name: "a silent second turn is empty", second: "", wantFirst: "first answer", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			state, out, inPw := newTurnOutputSession(t)
			_, first := runLinesTurn(t, state, out, inPw,
				turnOutputMessageLine("sess-test", "message-1", tt.wantFirst),
			)
			if first.Output != tt.wantFirst {
				t.Fatalf("first TurnResult.Output = %q, want %q", first.Output, tt.wantFirst)
			}

			var lines []string
			if tt.second != "" {
				lines = append(lines, turnOutputMessageLine("sess-test", "message-2", tt.second))
			}
			_, second := runLinesTurn(t, state, out, inPw, lines...)
			if second.Output != tt.want {
				t.Errorf("second TurnResult.Output = %q, want %q", second.Output, tt.want)
			}
		})
	}
}

func TestTurnOutputExcludesReplayedAndForeignChunks(t *testing.T) {
	t.Parallel()

	state, out, inPw := newTurnOutputSession(t)

	sendLine(t, inPw, turnOutputMessageLine("sess-test", "message-history", "replayed history"))
	syncPumpWithProbe(t, out, inPw, "sync-before-first")

	_, first := runLinesTurn(t, state, out, inPw,
		turnOutputMessageLine("other-session", "message-foreign", "foreign text"),
		turnOutputMessageLine("sess-test", "message-1", "real answer"),
	)
	if want := "real answer"; first.Output != want {
		t.Fatalf("first TurnResult.Output = %q, want %q", first.Output, want)
	}

	sendLine(t, inPw, turnOutputMessageLine("sess-test", "message-history", "between turns"))
	syncPumpWithProbe(t, out, inPw, "sync-before-second")

	_, second := runLinesTurn(t, state, out, inPw,
		turnOutputMessageLine("sess-test", "message-2", "next answer"),
	)
	if want := "next answer"; second.Output != want {
		t.Errorf("second TurnResult.Output = %q, want %q", second.Output, want)
	}
}

func TestTurnOutputRetainedOnPromptError(t *testing.T) {
	t.Parallel()

	state, out, inPw := newTurnOutputSession(t)
	var events []domain.AgentEvent
	outcomeCh := runTurnAsync(state, domain.RunTurnParams{Prompt: "go", OnEvent: collectEvents(&events)})
	promptID := out.awaitMethod(t, methodSessionPrompt)

	sendLine(t, inPw, turnOutputMessageLine("sess-test", "message-1", "partial answer"))
	respondErrorLine(t, inPw, promptID, -32603, "provider failed")

	outcome := waittest.Receive(t, outcomeCh, "turn outcome")
	if want := "partial answer"; outcome.result.Output != want {
		t.Errorf("TurnResult.Output = %q, want %q", outcome.result.Output, want)
	}
	agentErr, ok := errors.AsType[*domain.AgentError](outcome.err)
	if !ok || agentErr.Kind != domain.ErrResponseError {
		t.Errorf("RunTurn() error = %v, want *domain.AgentError of kind %q", outcome.err, domain.ErrResponseError)
	}
}

func TestTurnOutputRetainedOnCallerCancellation(t *testing.T) {
	t.Parallel()

	state, outPr, inPw := newTestSession(t, domain.AgentConfig{ReadTimeoutMS: 2000}, clientProtocolMaxLineBytes)
	out := newOutboundReader(outPr)
	markSessionKnown(state)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var events []domain.AgentEvent
	outcomeCh := runTurnAsyncCtx(ctx, state, domain.RunTurnParams{Prompt: "go", OnEvent: collectEvents(&events)})
	promptID := out.awaitMethod(t, methodSessionPrompt)

	sendLine(t, inPw, turnOutputMessageLine("sess-test", "message-1", "answer before cancel"))
	cancel()
	out.awaitMethod(t, methodSessionCancel)
	respondLine(t, inPw, promptID, promptResponse{StopReason: stopReasonCancelled})

	outcome := waittest.Receive(t, outcomeCh, "turn outcome")
	if want := "answer before cancel"; outcome.result.Output != want {
		t.Errorf("TurnResult.Output = %q, want %q", outcome.result.Output, want)
	}
	if outcome.result.ExitReason != domain.EventTurnCancelled {
		t.Errorf("TurnResult.ExitReason = %q, want %q", outcome.result.ExitReason, domain.EventTurnCancelled)
	}
}

func TestTurnOutputRetainedOnStreamEnd(t *testing.T) {
	t.Parallel()

	state, out, inPw := newTurnOutputSession(t)
	var events []domain.AgentEvent
	outcomeCh := runTurnAsync(state, domain.RunTurnParams{Prompt: "go", OnEvent: collectEvents(&events)})
	out.awaitMethod(t, methodSessionPrompt)

	sendLine(t, inPw, turnOutputMessageLine("sess-test", "message-1", "answer before the stream ended"))
	_ = inPw.Close()

	outcome := waittest.Receive(t, outcomeCh, "turn outcome")
	if want := "answer before the stream ended"; outcome.result.Output != want {
		t.Errorf("TurnResult.Output = %q, want %q", outcome.result.Output, want)
	}
	agentErr, ok := errors.AsType[*domain.AgentError](outcome.err)
	if !ok || agentErr.Kind != domain.ErrPortExit {
		t.Errorf("RunTurn() error = %v, want *domain.AgentError of kind %q", outcome.err, domain.ErrPortExit)
	}
}

func TestTurnOutputParsesAsSpecEval(t *testing.T) {
	t.Parallel()

	answer := "```json\n{\"verdict\":\"refine\",\"summary\":\"missing file refs\",\"gaps\":[{\"category\":\"files\",\"severity\":\"major\",\"description\":\"names a missing package\",\"files\":[\"internal/nope\"],\"symbols\":[\"Nope\"]}]}\n```\n"
	runes := []rune(answer)

	state, out, inPw := newTurnOutputSession(t)
	lines := []string{turnOutputMessageLine("sess-test", "message-1", "I reviewed the spec against the checkout.")}
	lines = append(lines, turnOutputToolLines()...)
	lines = append(lines,
		turnOutputMessageLine("sess-test", "message-2", string(runes[:12])),
		turnOutputMessageLine("sess-test", "message-2", string(runes[12:60])),
		turnOutputMessageLine("sess-test", "message-2", string(runes[60:])),
	)
	_, result := runLinesTurn(t, state, out, inPw, lines...)

	if want := "I reviewed the spec against the checkout.\n" + answer; result.Output != want {
		t.Fatalf("TurnResult.Output = %q, want %q", result.Output, want)
	}
	parsed, err := readiness.ParseEval(result.Output)
	if err != nil {
		t.Fatalf("ParseEval(Output) error = %v, want nil", err)
	}
	if parsed.Verdict != readiness.EvalVerdictRefine || parsed.Summary != "missing file refs" || len(parsed.Gaps) != 1 {
		t.Fatalf("ParseEval(Output) = %+v, want a refine verdict with one gap", parsed)
	}
	gap := parsed.Gaps[0]
	if gap.Category != "files" || gap.Severity != "major" || len(gap.Files) != 1 || gap.Files[0] != "internal/nope" ||
		len(gap.Symbols) != 1 || gap.Symbols[0] != "Nope" {
		t.Errorf("gap = %+v, want the files/major gap naming internal/nope and Nope", gap)
	}
}

func TestTurnOutputParsesAsRefinement(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		text string
	}{
		{
			name: "a refined spec starting a later message",
			text: "REFINED_SPEC\n## Acceptance criteria\n- done when it builds\n- covered by tests\n",
		},
		{
			name: "an open question starting a later message",
			text: "OPEN_QUESTION\n- which account owns the data\n- who approves the rollout\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			runes := []rune(tt.text)
			state, out, inPw := newTurnOutputSession(t)
			lines := []string{turnOutputMessageLine("sess-test", "message-1", "I rewrote the design below.")}
			lines = append(lines, turnOutputToolLines()...)
			lines = append(lines,
				turnOutputMessageLine("sess-test", "message-2", string(runes[:10])),
				turnOutputMessageLine("sess-test", "message-2", string(runes[10:])),
			)
			_, result := runLinesTurn(t, state, out, inPw, lines...)

			if want := "I rewrote the design below.\n" + tt.text; result.Output != want {
				t.Fatalf("TurnResult.Output = %q, want %q", result.Output, want)
			}
			parsed := readiness.ParseRefinement(result.Output)
			if strings.HasPrefix(tt.text, "REFINED_SPEC") {
				if parsed.Outcome != readiness.OutcomeSpec {
					t.Fatalf("ParseRefinement(Output) = %+v, want a spec", parsed)
				}
				if want := "## Acceptance criteria\n- done when it builds\n- covered by tests"; parsed.Spec != want {
					t.Errorf("spec = %q, want %q", parsed.Spec, want)
				}
				return
			}
			if parsed.Outcome != readiness.OutcomeQuestion {
				t.Fatalf("ParseRefinement(Output) = %+v, want a question", parsed)
			}
			wantQuestions := []string{"which account owns the data", "who approves the rollout"}
			if len(parsed.Questions) != len(wantQuestions) {
				t.Fatalf("questions = %q, want %q", parsed.Questions, wantQuestions)
			}
			for i := range wantQuestions {
				if parsed.Questions[i] != wantQuestions[i] {
					t.Errorf("question %d = %q, want %q", i, parsed.Questions[i], wantQuestions[i])
				}
			}
		})
	}
}
