package config

import (
	"fmt"
	"slices"
)

// RestartOnlySnapshot captures the effective values of the settings a
// running process cannot re-apply after construction: the tracker
// connection fields the adapter was built from, the extension block of
// every provider kind an adapter was constructed from (the tracker
// kind, the CI provider, every reaction provider, and the label
// command provider), the frozen reaction configuration, and the
// database, server, and logging settings read once at startup. Each
// setting maps to a fingerprint of its effective value after
// environment expansion, so two snapshots compare by fingerprint only.
// A fingerprint is internal state: it is never logged and never
// serialized.
func (c ServiceConfig) RestartOnlySnapshot() map[string]string {
	snapshot := map[string]string{
		"tracker.kind":        fingerprint(c.Tracker.Kind),
		"tracker.endpoint":    fingerprint(c.Tracker.Endpoint),
		"tracker.api_key":     fingerprint(c.Tracker.APIKey),
		"tracker.project":     fingerprint(c.Tracker.Project),
		"tracker.api_version": fingerprint(c.Tracker.APIVersion),
		"tracker.issue_types": fingerprint(c.Tracker.IssueTypes),
		"db_path":             fingerprint(c.DBPath),
	}

	if c.Tracker.Kind != "" {
		if section, ok := c.extensions[c.Tracker.Kind]; ok && section != nil {
			snapshot["tracker."+c.Tracker.Kind] = fingerprint(section)
		}
	}

	// Adapters are also frozen at construction from the extension
	// blocks named by their providers: the CI provider, every
	// reaction's provider, and the label commands provider each merged
	// their block into a constructor at startup. Track the union of
	// those blocks under their top-level names, deduplicated against
	// the tracker kind above.
	providers := map[string]bool{}
	if c.CIFeedback.Kind != "" {
		providers[c.CIFeedback.Kind] = true
	}
	for _, reaction := range c.Reactions {
		if reaction.Provider != "" {
			providers[reaction.Provider] = true
		}
	}
	if c.LabelCommands.Provider != "" {
		providers[c.LabelCommands.Provider] = true
	}
	for kind := range providers {
		if kind == c.Tracker.Kind {
			continue
		}
		if section, ok := c.extensions[kind]; ok && section != nil {
			snapshot[kind] = fingerprint(section)
		}
	}

	server := c.ExtensionSection("server")
	snapshot["server.port"] = fingerprint(server["port"])
	snapshot["server.host"] = fingerprint(server["host"])

	logging := c.ExtensionSection("logging")
	snapshot["logging.level"] = fingerprint(logging["level"])
	snapshot["logging.format"] = fingerprint(logging["format"])

	// The ci_failure kind folds into CIFeedback. Only its provider, log
	// excerpt bound, and triage block are frozen at construction; its
	// retry, escalation, and watch-window fields re-read each tick.
	snapshot["reactions.ci_failure.provider"] = fingerprint(c.CIFeedback.Kind)
	snapshot["reactions.ci_failure.max_log_lines"] = fingerprint(c.CIFeedback.MaxLogLines)
	snapshot["reactions.ci_failure.triage"] = fingerprint(c.CIFeedback.Triage)

	// Every other reaction kind is captured whole at construction,
	// including whether the kind is active at all, so the block is
	// compared as one setting.
	for kind, reaction := range c.Reactions {
		snapshot["reactions."+kind] = fingerprint(reaction)
	}
	snapshot["reactions.label_commands"] = fingerprint(c.LabelCommands)

	return snapshot
}

// RestartOnlySnapshotExcluding returns RestartOnlySnapshot with the
// named settings removed. A setting an explicit CLI flag shadows
// keeps its CLI-resolved value no matter what the workflow says, so
// its workflow value must not participate in the restart-only
// comparison; callers pass those setting names here.
func (c ServiceConfig) RestartOnlySnapshotExcluding(excluded map[string]bool) map[string]string {
	snapshot := c.RestartOnlySnapshot()
	for name := range excluded {
		delete(snapshot, name)
	}
	return snapshot
}

// RestartOnlyDifferences returns the sorted names of the settings whose
// fingerprints differ between two [ServiceConfig.RestartOnlySnapshot]
// values. A setting present in only one snapshot counts as differing.
// The names are the dotted WORKFLOW.md setting names, suitable for a
// log record; values never appear in the result.
func RestartOnlyDifferences(startup, current map[string]string) []string {
	var diffs []string
	for name, before := range startup {
		if after, ok := current[name]; !ok || after != before {
			diffs = append(diffs, name)
		}
	}
	for name := range current {
		if _, ok := startup[name]; !ok {
			diffs = append(diffs, name)
		}
	}
	slices.Sort(diffs)
	return diffs
}

// fingerprint reduces one effective setting value to a comparable text
// form. Maps print with sorted keys, so equal sections fingerprint
// equally regardless of insertion order.
func fingerprint(value any) string {
	return fmt.Sprintf("%#v", value)
}
