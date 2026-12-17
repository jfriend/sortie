package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sortie-ai/sortie/internal/domain"
)

var _ domain.PRRepairSource = (*GitHubSCMAdapter)(nil)

// prRepairListPages bounds the open pull request listing to 1000 pull
// requests per pass.
const prRepairListPages = 10

// prRepairDetailChunk is the number of pull requests one detail query reads.
const prRepairDetailChunk = 10

// prRepairFilePages bounds the file listing at GitHub's own 3000-file cap.
const prRepairFilePages = 30

const prRepairListQuery = `query($owner: String!, $repo: String!, $cursor: String) {
  repository(owner: $owner, name: $repo) {
    pullRequests(states: OPEN, first: 100, after: $cursor) {
      pageInfo { hasNextPage endCursor }
      nodes { number headRefName }
    }
  }
}`

type prRepairListData struct {
	Repository *struct {
		PullRequests struct {
			PageInfo struct {
				HasNextPage bool   `json:"hasNextPage"`
				EndCursor   string `json:"endCursor"`
			} `json:"pageInfo"`
			Nodes []struct {
				Number      int    `json:"number"`
				HeadRefName string `json:"headRefName"`
			} `json:"nodes"`
		} `json:"pullRequests"`
	} `json:"repository"`
}

const prRepairContextsFields = `nodes {
              __typename
              ... on CheckRun { name conclusion status startedAt%s }
              ... on StatusContext { context state createdAt%s }
            }`

// prRepairDetailFields reads one pull request. The single %s takes the
// head commit contexts block, which carries the pull request number in
// its isRequired arguments and so cannot live in a fragment.
const prRepairDetailFields = `{
      number url headRefName headRefOid baseRefName isDraft mergeable mergeStateStatus isInMergeQueue updatedAt
      autoMergeRequest { enabledAt }
      labels(first: 100) { nodes { name } }
      timelineItems(last: 10, itemTypes: [ADDED_TO_MERGE_QUEUE_EVENT, REMOVED_FROM_MERGE_QUEUE_EVENT, AUTO_MERGE_ENABLED_EVENT, AUTO_MERGE_DISABLED_EVENT]) {
        nodes {
          __typename
          ... on AddedToMergeQueueEvent { createdAt actor { login } }
          ... on AutoMergeEnabledEvent { createdAt actor { login } }
          ... on AutoMergeDisabledEvent { createdAt reason reasonCode actor { login } }
          ... on RemovedFromMergeQueueEvent {
            createdAt reason actor { login }
            beforeCommit { oid statusCheckRollup { contexts(first: 100) { %s } } }
          }
        }
      }
      commits(last: 1) { nodes { commit { oid committedDate statusCheckRollup { contexts(first: 100) { %s } } } } }
    }`

type prRepairActor struct {
	Login string `json:"login"`
}

type prRepairContextNode struct {
	Typename   string `json:"__typename"`
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
	Status     string `json:"status"`
	StartedAt  string `json:"startedAt"`
	Context    string `json:"context"`
	State      string `json:"state"`
	CreatedAt  string `json:"createdAt"`
	IsRequired bool   `json:"isRequired"`
}

type prRepairRollup struct {
	Contexts struct {
		Nodes []prRepairContextNode `json:"nodes"`
	} `json:"contexts"`
}

type prRepairDetailNode struct {
	Number           int    `json:"number"`
	URL              string `json:"url"`
	HeadRefName      string `json:"headRefName"`
	HeadRefOid       string `json:"headRefOid"`
	BaseRefName      string `json:"baseRefName"`
	IsDraft          bool   `json:"isDraft"`
	Mergeable        string `json:"mergeable"`
	MergeStateStatus string `json:"mergeStateStatus"`
	IsInMergeQueue   bool   `json:"isInMergeQueue"`
	UpdatedAt        string `json:"updatedAt"`
	AutoMergeRequest *struct {
		EnabledAt string `json:"enabledAt"`
	} `json:"autoMergeRequest"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	TimelineItems struct {
		Nodes []struct {
			Typename     string         `json:"__typename"`
			CreatedAt    string         `json:"createdAt"`
			Reason       string         `json:"reason"`
			ReasonCode   string         `json:"reasonCode"`
			Actor        *prRepairActor `json:"actor"`
			BeforeCommit *struct {
				OID               string          `json:"oid"`
				StatusCheckRollup *prRepairRollup `json:"statusCheckRollup"`
			} `json:"beforeCommit"`
		} `json:"nodes"`
	} `json:"timelineItems"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				OID               string          `json:"oid"`
				CommittedDate     string          `json:"committedDate"`
				StatusCheckRollup *prRepairRollup `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

type prRepairDetailData struct {
	Repository map[string]*prRepairDetailNode `json:"repository"`
}

// ListPRRepairCandidates lists the open pull requests whose head starts
// with headPrefix, then reads each one's merge state, labels, latest
// merge-queue and auto-merge events and head checks with GraphQL. It
// makes one listing query per 100 open pull requests and one detail query
// per ten matching ones, and writes nothing.
func (a *GitHubSCMAdapter) ListPRRepairCandidates(ctx context.Context, owner, repo, headPrefix string) ([]domain.PRRepairCandidate, error) {
	var numbers []int
	var cursor any
	for range prRepairListPages {
		envelope := graphqlResponseEnvelope[prRepairListData]{}
		vars := map[string]any{"owner": owner, "repo": repo, "cursor": cursor}
		if err := a.postGraphQL(ctx, prRepairListQuery, vars, &envelope); err != nil {
			return nil, err
		}
		if envelope.Data.Repository == nil {
			return nil, &domain.SCMError{Kind: domain.ErrSCMPayload, Message: "graphql response missing repository payload"}
		}
		prs := envelope.Data.Repository.PullRequests
		for _, n := range prs.Nodes {
			if strings.HasPrefix(n.HeadRefName, headPrefix) {
				numbers = append(numbers, n.Number)
			}
		}
		if !prs.PageInfo.HasNextPage || prs.PageInfo.EndCursor == "" {
			break
		}
		cursor = prs.PageInfo.EndCursor
	}
	sort.Ints(numbers)

	out := make([]domain.PRRepairCandidate, 0, len(numbers))
	for start := 0; start < len(numbers); start += prRepairDetailChunk {
		end := min(start+prRepairDetailChunk, len(numbers))
		query := buildPRRepairDetailQuery(numbers[start:end])
		envelope := graphqlResponseEnvelope[prRepairDetailData]{}
		if err := a.postGraphQL(ctx, query, map[string]any{"owner": owner, "repo": repo}, &envelope); err != nil {
			return nil, err
		}
		for _, n := range numbers[start:end] {
			node := envelope.Data.Repository[prRepairAlias(n)]
			if node == nil {
				continue
			}
			out = append(out, normalizePRRepairNode(node))
		}
	}
	return out, nil
}

func prRepairAlias(n int) string { return "pr" + strconv.Itoa(n) }

func buildPRRepairDetailQuery(numbers []int) string {
	var b strings.Builder
	b.WriteString("query($owner: String!, $repo: String!) {\n  repository(owner: $owner, name: $repo) {\n")
	plain := fmt.Sprintf(prRepairContextsFields, "", "")
	for _, n := range numbers {
		required := fmt.Sprintf(" isRequired(pullRequestNumber: %d)", n)
		head := fmt.Sprintf(prRepairContextsFields, required, required)
		fmt.Fprintf(&b, "    %s: pullRequest(number: %d) %s\n", prRepairAlias(n), n, fmt.Sprintf(prRepairDetailFields, plain, head))
	}
	b.WriteString("  }\n}")
	return b.String()
}

func parsePRRepairTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func normalizePRRepairChecks(r *prRepairRollup) []domain.PRCheck {
	if r == nil {
		return nil
	}
	checks := make([]domain.PRCheck, 0, len(r.Contexts.Nodes))
	for _, n := range r.Contexts.Nodes {
		switch n.Typename {
		case "CheckRun":
			checks = append(checks, domain.PRCheck{
				Name: n.Name, Conclusion: strings.ToUpper(n.Conclusion), Status: strings.ToUpper(n.Status),
				StartedAt: parsePRRepairTime(n.StartedAt), Required: n.IsRequired,
			})
		case "StatusContext":
			checks = append(checks, domain.PRCheck{
				Name: n.Context, Conclusion: strings.ToUpper(n.State),
				StartedAt: parsePRRepairTime(n.CreatedAt), Required: n.IsRequired,
			})
		}
	}
	return checks
}

func normalizePRRepairNode(n *prRepairDetailNode) domain.PRRepairCandidate {
	c := domain.PRRepairCandidate{
		Number:           n.Number,
		URL:              n.URL,
		HeadRef:          n.HeadRefName,
		HeadSHA:          n.HeadRefOid,
		BaseRef:          n.BaseRefName,
		Draft:            n.IsDraft,
		Mergeable:        strings.ToUpper(n.Mergeable),
		MergeStateStatus: strings.ToUpper(n.MergeStateStatus),
		InMergeQueue:     n.IsInMergeQueue,
		AutoMergeArmed:   n.AutoMergeRequest != nil,
		UpdatedAt:        parsePRRepairTime(n.UpdatedAt),
	}
	for _, l := range n.Labels.Nodes {
		c.Labels = append(c.Labels, l.Name)
	}
	if len(n.Commits.Nodes) > 0 {
		commit := n.Commits.Nodes[0].Commit
		c.HeadCommittedAt = parsePRRepairTime(commit.CommittedDate)
		c.HeadChecks = normalizePRRepairChecks(commit.StatusCheckRollup)
		if c.HeadSHA == "" {
			c.HeadSHA = commit.OID
		}
	}
	for _, item := range n.TimelineItems.Nodes {
		ev := domain.PRQueueEvent{At: parsePRRepairTime(item.CreatedAt), Reason: item.Reason}
		if item.Actor != nil {
			ev.Actor = item.Actor.Login
		}
		switch item.Typename {
		case "AddedToMergeQueueEvent":
			ev.Kind = domain.PRQueueEventAdded
		case "RemovedFromMergeQueueEvent":
			ev.Kind = domain.PRQueueEventRemoved
			if item.BeforeCommit != nil {
				ev.MergeGroupSHA = item.BeforeCommit.OID
				ev.MergeGroupChecks = normalizePRRepairChecks(item.BeforeCommit.StatusCheckRollup)
			}
		case "AutoMergeEnabledEvent":
			ev.Kind = domain.PRQueueEventAutoMergeEnabled
		case "AutoMergeDisabledEvent":
			ev.Kind = domain.PRQueueEventAutoMergeDisabled
			if ev.Reason == "" {
				ev.Reason = item.ReasonCode
			}
		default:
			continue
		}
		c.QueueEvents = append(c.QueueEvents, ev)
	}
	sort.SliceStable(c.QueueEvents, func(i, j int) bool { return c.QueueEvents[i].At.Before(c.QueueEvents[j].At) })
	return c
}

type prRepairFileJSON struct {
	Filename         string `json:"filename"`
	Status           string `json:"status"`
	PreviousFilename string `json:"previous_filename"`
}

// ListPullRequestFiles returns every file the pull request changes, with
// its status and, for a rename, its old path.
func (a *GitHubSCMAdapter) ListPullRequestFiles(ctx context.Context, owner, repo string, number int) ([]domain.PRFile, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/files", url.PathEscape(owner), url.PathEscape(repo), number)
	var files []domain.PRFile
	for page := 1; page <= prRepairFilePages; page++ {
		params := url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}
		body, _, err := a.client.Get(ctx, path, params)
		if err != nil {
			return nil, err
		}
		var batch []prRepairFileJSON
		if err := json.Unmarshal(body, &batch); err != nil {
			return nil, &domain.SCMError{Kind: domain.ErrSCMPayload, Message: "failed to parse pull request files", Err: err}
		}
		for _, f := range batch {
			files = append(files, domain.PRFile{Path: f.Filename, PreviousPath: f.PreviousFilename, Status: strings.ToLower(f.Status)})
		}
		if len(batch) < 100 {
			break
		}
	}
	return files, nil
}
