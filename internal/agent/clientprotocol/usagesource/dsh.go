package usagesource

import (
	"encoding/json"

	"github.com/sortie-ai/sortie/internal/agent/agentcore"
	"github.com/sortie-ai/sortie/internal/agent/jsonrpc"
	"github.com/sortie-ai/sortie/internal/agent/usage"
)

// DeepSeekHarnessName is the agentInfo.name dsh --profile acp reports. The
// declaration is registered under it and selected by that handshake name.
const DeepSeekHarnessName = "deepseek-harness-acp"

const dshExecutableName = "dsh"

const dshPackageName = "@deepseek-ai/dsh"

func init() {
	Declarations.Register(DeepSeekHarnessName, Declaration{
		Live: usage.Source{
			Category: usage.SourceProtocol,
			Strategy: usage.StrategyLive,
			Spend: usage.SpendDeclaration{
				Shape:             usage.SpendPerTurn,
				CacheInInput:      false,
				ReasoningInOutput: true,
			},
		},
		PromptSpend:     dshPromptSpend,
		Records:         dshRecords,
		ReadRecords:     dshReadRecords,
		RereadAfterExit: true,
		PromptError:     dshPromptError,
		Launches: func(target agentcore.LaunchTarget) bool {
			return commandNamesRuntime(target, dshExecutableName, dshPackageName)
		},
	})
}

// dshPromptSpend reads nothing from a prompt result. The protocol result
// carries no token counts for this runtime; the session log is the figure.
func dshPromptSpend(json.RawMessage) *usage.SpendReading { return nil }

// dshPromptError classifies a prompt error the harness left after its own
// retries. HTTP 429 and 5xx, and the harness codes for those statuses, are
// transient provider failures. A 400, 401, or 403 is not.
func dshPromptError(e jsonrpc.Error) PromptVerdict {
	if verdict := promptProviderVerdict(e); verdict.Transient {
		return verdict
	}
	if _, decisive := structuredProviderTransient(e); decisive {
		return PromptVerdict{}
	}
	if transientProviderText(e.Message, dataText(e.Data)) {
		return PromptVerdict{Transient: true}
	}
	return PromptVerdict{}
}
