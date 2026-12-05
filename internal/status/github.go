package status

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	githubPageSize = 100

	githubMaxPages = 10
	renovateLogin  = "renovate[bot]"
)

type GitHub struct {
	BaseURL    string
	Repo       string
	OwnerLogin string
	HTTP       *http.Client
	Deadline   time.Duration
}

func NewGitHub(repo, ownerLogin string) *GitHub {
	return &GitHub{
		BaseURL:    "https://api.github.com",
		Repo:       repo,
		OwnerLogin: ownerLogin,
		HTTP:       &http.Client{Timeout: 15 * time.Second},
		Deadline:   30 * time.Second,
	}
}

type OpenItem struct {
	Number  int      `json:"number"`
	Kind    string   `json:"kind"`
	Labels  []string `json:"labels"`
	Opened  string   `json:"opened"`
	AgeDays int      `json:"age_days"`
	Author  string   `json:"author"`
}

type ghItem struct {
	Number      int       `json:"number"`
	CreatedAt   time.Time `json:"created_at"`
	User        *ghUser   `json:"user"`
	Labels      []ghLabel `json:"labels"`
	PullRequest *struct{} `json:"pull_request"`
}

type ghUser struct {
	Login string `json:"login"`
}

type ghLabel struct {
	Name string `json:"name"`
}

func (g *GitHub) OpenItems(ctx context.Context, now time.Time) ([]OpenItem, error) {
	ctx, cancel := context.WithTimeout(ctx, g.Deadline)
	defer cancel()
	items := []OpenItem{}
	for page := 1; ; page++ {
		if page > githubMaxPages {
			return nil, fmt.Errorf("github issues: more than %d open items", githubMaxPages*githubPageSize)
		}
		batch, err := g.page(ctx, page)
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("github issues: no complete answer within %s", g.Deadline)
		}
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
		limited := resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests
		if limited && resp.Header.Get("X-RateLimit-Remaining") == "0" {
			return nil, rateLimited(resp.Header.Get("X-RateLimit-Reset"))
		}
		return nil, fmt.Errorf("github issues: HTTP %d", resp.StatusCode)
	}
	var batch []ghItem
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&batch); err != nil {
		return nil, fmt.Errorf("github issues: unreadable response: %w", err)
	}
	return batch, nil
}

func rateLimited(reset string) error {
	unix, err := strconv.ParseInt(reset, 10, 64)
	if err != nil {
		return errors.New("github issues: rate limited")
	}
	return fmt.Errorf("github issues: rate limited until %s", time.Unix(unix, 0).UTC().Format(time.RFC3339))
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
