package domain

// PRChangedFile is one file a pull request changes, with the size of
// its diff. Adapters fill it from the provider's file list.
type PRChangedFile struct {
	// Path is the repository-relative path after the change.
	Path string

	// PreviousPath is the path before a rename or copy. Empty otherwise.
	PreviousPath string

	// Additions is the number of lines added in the diff.
	Additions int

	// Deletions is the number of lines removed in the diff.
	Deletions int

	// ChangeType is the provider's change kind, lowercased: added,
	// removed, modified, renamed, copied, changed, or unchanged.
	ChangeType string
}
