package status

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	githubPageSize = 100
	// githubMaxPages bounds the work per check. More open items than this is
	// an error, not a silently shortened list.
	githubMaxPages = 10
	renovateLogin  = "renovate[bot]"
)

// GitHub reads the open issues and pull requests of one public repository.
// It sends no token: the repository is public and the rate limit is ample
// for a weekly check.
type GitHub struct {
	BaseURL    string // https://api.github.com; tests point it at httptest
	Repo       string // owner/name
	OwnerLogin string
	HTTP       *http.Client
}

// NewGitHub returns a client for the public GitHub API.
func NewGitHub(repo, ownerLogin string) *GitHub {
	return &GitHub{BaseURL: "https://api.github.com", Repo: repo, OwnerLogin: ownerLogin, HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// OpenItem is what the model sees about one open issue or pull request.
// Titles and bodies are deliberately absent: they are written by others, and
// returning them would make them prompt input for the check.
type OpenItem struct {
	Number  int      `json:"number"`
	Kind    string   `json:"kind"`   // issue or pr
	Labels  []string `json:"labels"` // label names only
	Opened  string   `json:"opened"` // UTC date
	AgeDays int      `json:"age_days"`
	Author  string   `json:"author"` // owner, renovate or other; never the login
}

// ghItem decodes only the fields OpenItem needs. Title and body are not
// declared, so the JSON decoder drops them.
type ghItem struct {
	Number      int       `json:"number"`
	CreatedAt   time.Time `json:"created_at"`
	User        *ghUser   `json:"user"`
	Labels      []ghLabel `json:"labels"`
	PullRequest *struct{} `json:"pull_request"` // present on pull requests only
}

type ghUser struct {
	Login string `json:"login"`
}

type ghLabel struct {
	Name string `json:"name"`
}

// OpenItems returns every open issue and pull request, oldest number first.
// now is the reference for the age.
func (g *GitHub) OpenItems(ctx context.Context, now time.Time) ([]OpenItem, error) {
	items := []OpenItem{}
	for page := 1; ; page++ {
		if page > githubMaxPages {
			return nil, fmt.Errorf("github issues: more than %d open items", githubMaxPages*githubPageSize)
		}
		batch, err := g.page(ctx, page)
		if err != nil {
			return nil, err
		}
		for _, item := range batch {
			items = append(items, item.open(now, g.OwnerLogin))
		}
		if len(batch) < githubPageSize {
			break
		}
	}
	slices.SortFunc(items, func(a, b OpenItem) int { return cmp.Compare(a.Number, b.Number) })
	return items, nil
}

// page fetches one page of the issues endpoint, which lists pull requests too.
func (g *GitHub) page(ctx context.Context, page int) ([]ghItem, error) {
	url := fmt.Sprintf("%s/repos/%s/issues?state=open&per_page=%d&page=%d", g.BaseURL, g.Repo, githubPageSize, page)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("github issues: invalid request")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "assistant-tools")
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github issues: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, fmt.Errorf("github issues: HTTP %d", resp.StatusCode)
	}
	var batch []ghItem
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&batch); err != nil {
		return nil, fmt.Errorf("github issues: unreadable response: %w", err)
	}
	return batch, nil
}

func (it ghItem) open(now time.Time, ownerLogin string) OpenItem {
	kind := "issue"
	if it.PullRequest != nil {
		kind = "pr"
	}
	labels := make([]string, 0, len(it.Labels))
	for _, l := range it.Labels {
		labels = append(labels, l.Name)
	}
	age := max(int(now.Sub(it.CreatedAt)/(24*time.Hour)), 0)
	return OpenItem{
		Number:  it.Number,
		Kind:    kind,
		Labels:  labels,
		Opened:  it.CreatedAt.UTC().Format(time.DateOnly),
		AgeDays: age,
		Author:  authorClass(it.User, ownerLogin),
	}
}

// authorClass reduces the author to a class. The login itself stays out of
// the output: only the owner and Renovate are named.
func authorClass(user *ghUser, ownerLogin string) string {
	switch {
	case user == nil:
		return "other"
	case strings.EqualFold(user.Login, ownerLogin):
		return "owner"
	case strings.EqualFold(user.Login, renovateLogin):
		return "renovate"
	default:
		return "other"
	}
}
