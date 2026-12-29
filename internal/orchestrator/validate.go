package orchestrator

import (
	"fmt"
	"strings"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/registry"
)

// ValidateConfigForPromotion checks whether a parsed config is safe to
// promote as the effective config for ongoing orchestration operations
// (reconciliation, retry scheduling, worker exit handling). Returns an
// error if the config would cause incorrect behavior in these paths.
//
// meta is the registration of cfg.Tracker.Kind; an unregistered kind passes
// the zero value. A tracker that requires terminal states is refused an
// empty tracker.terminal_states, and every tracker is refused a blank entry
// in either state list, because a blank state would match an issue that
// reads no state. The last two rules return a [*config.ConfigError].
//
// It is compatible with [workflow.WithValidateFunc] once bound to a meta
// lookup, so that [workflow.Manager] can gate config promotion on
// domain-level safety rules without coupling to orchestration internals.
//
// A tracker.query_filter the adapter's own validation rejects also
// blocks promotion: the running adapter would keep its previous filter
// while the promoted config claimed the new one, so the reload is
// refused whole and the last-good configuration (filter included) stays
// in force. Every other tracker validation diagnostic keeps its current
// semantics: promotion proceeds and the per-tick dispatch preflight
// reports it.
func ValidateConfigForPromotion(cfg config.ServiceConfig, meta registry.TrackerMeta) error {
	if meta.RequiresTerminalStates && len(cfg.Tracker.TerminalStates) == 0 {
		return &config.ConfigError{
			Field: "tracker.terminal_states",
			Message: fmt.Sprintf("must name at least one state for tracker kind %q: a closed issue reads as its first entry",
				cfg.Tracker.Kind),
		}
	}
	if len(cfg.Tracker.ActiveStates) == 0 && len(cfg.Tracker.TerminalStates) == 0 {
		return fmt.Errorf("tracker.active_states and tracker.terminal_states are both empty; at least one must be configured")
	}
	if err := checkNoBlankState("tracker.active_states", cfg.Tracker.ActiveStates); err != nil {
		return err
	}
	if err := checkNoBlankState("tracker.terminal_states", cfg.Tracker.TerminalStates); err != nil {
		return err
	}
	return checkQueryFilterForPromotion(cfg, meta)
}

// TrackerConfigFields projects the tracker fields of cfg into the
// shape adapter config validation consumes. The promotion gate and
// the offline validate command build the same projection so their
// verdicts cannot drift.
func TrackerConfigFields(cfg config.ServiceConfig) registry.TrackerConfigFields {
	return registry.TrackerConfigFields{
		Kind:            cfg.Tracker.Kind,
		Project:         cfg.Tracker.Project,
		Endpoint:        cfg.Tracker.Endpoint,
		APIKey:          cfg.Tracker.APIKey,
		ActiveStates:    cfg.Tracker.ActiveStates,
		TerminalStates:  cfg.Tracker.TerminalStates,
		HandoffState:    cfg.Tracker.HandoffState,
		InProgressState: cfg.Tracker.InProgressState,
		QueryFilter:     cfg.Tracker.QueryFilter,
		APIVersion:      cfg.Tracker.APIVersion,
		IssueTypes:      cfg.Tracker.IssueTypes,
	}
}

// checkQueryFilterForPromotion runs the tracker's own config validation
// and refuses promotion only on a tracker.query_filter.invalid error:
// that is the one diagnostic whose underlying value the live adapter
// would silently keep serving its previous form of.
func checkQueryFilterForPromotion(cfg config.ServiceConfig, meta registry.TrackerMeta) error {
	if meta.ValidateTrackerConfig == nil {
		return nil
	}
	for _, d := range meta.ValidateTrackerConfig(TrackerConfigFields(cfg)) {
		if d.Check == "tracker.query_filter.invalid" && d.Severity != "warning" {
			// Fixed message: this error reaches runtime logs and the
			// health payload, while the adapter diagnostic can quote
			// the filter text itself, so the detail is deliberately
			// not carried on this error. The offline validate command
			// re-derives the detailed diagnostic from the tracker
			// validation when it reports this check.
			return &config.ConfigError{
				Field:   "tracker.query_filter",
				Check:   d.Check,
				Message: "tracker.query_filter is invalid; run `sortie validate` for the detailed diagnostic",
			}
		}
	}
	return nil
}

func checkNoBlankState(field string, states []string) error {
	for i, state := range states {
		if strings.TrimSpace(state) == "" {
			return &config.ConfigError{
				Field:   fmt.Sprintf("%s[%d]", field, i),
				Message: "needs a state name with a character other than white space",
			}
		}
	}
	return nil
}
