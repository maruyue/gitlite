// Package remote is a GitHub Git Data API client. It is the only way gitlite
// talks to a repository; there is no local git repository and no push.
package remote

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gitlite/internal/gitobj"
)

const GitHubAPI = "https://api.github.com"

type Client struct {
	Repo  string
	Token string
	HTTP  *http.Client
}

type Identity struct {
	Name  string
	Email string
	Date  time.Time
}

type TreeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Size int64  `json:"size"`
}

type Commit struct {
	SHA       string
	Message   string
	Tree      string
	Parents   []string
	Author    Identity
	Committer Identity
}

type File struct {
	Filename string
	Status   string
}

// Change is one entry of a create-tree request.
type Change struct {
	Path   string
	Mode   string
	Type   string
	SHA    string
	Delete bool
}

var (
	ErrNotFound  = errors.New("remote object not found")
	ErrOutOfDate = errors.New("remote ref moved (out of date)")
	ErrTruncated = errors.New("remote tree is truncated")
	ErrBadBlob   = errors.New("remote blob checksum mismatch")
)

type HTTPError struct {
	Status  int
	Message string
}

func (e *HTTPError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
}

func New(repo, token string) *Client {
	return &Client{
		Repo:  strings.Trim(repo, "/"),
		Token: token,
		HTTP: &http.Client{
			Timeout: 90 * time.Second,
		},
	}
}

func (c *Client) apiURL(path string) string {
	return GitHubAPI + "/repos/" + c.Repo + path
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	var lastErr error
	attempts := 1
	if method == http.MethodGet {
		attempts = 3
	}
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(300*(1<<uint(i-1))) * time.Millisecond):
			}
		}
		var rd io.Reader
		if raw != nil {
			rd = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.apiURL(path), rd)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "gitlite/0.1")
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
		if raw != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out != nil && len(data) > 0 {
				if err := json.Unmarshal(data, out); err != nil {
					return fmt.Errorf("decode response: %w", err)
				}
			}
			return nil
		}
		msg := strings.TrimSpace(string(data))
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &e) == nil && e.Message != "" {
			msg = e.Message
		}
		he := &HTTPError{Status: resp.StatusCode, Message: msg}
		if resp.StatusCode == 404 {
			return fmt.Errorf("%w: %s", ErrNotFound, msg)
		}
		if resp.StatusCode == 409 || resp.StatusCode == 422 {
			if method == http.MethodPatch {
				return fmt.Errorf("%w: %s", ErrOutOfDate, msg)
			}
		}
		if resp.StatusCode >= 500 {
			lastErr = he
			continue
		}
		return he
	}
	return lastErr
}

func escapeBranch(branch string) string {
	seg := strings.Split(branch, "/")
	for i := range seg {
		seg[i] = url.PathEscape(seg[i])
	}
	return strings.Join(seg, "/")
}

func (c *Client) refURL(branch string) string {
	return "/git/ref/heads/" + escapeBranch(branch)
}

func (c *Client) Head(ctx context.Context, branch string) (string, error) {
	var out struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA  string `json:"sha"`
			Type string `json:"type"`
		} `json:"object"`
	}
	if err := c.do(ctx, http.MethodGet, c.refURL(branch), nil, &out); err != nil {
		if errors.Is(err, ErrNotFound) {
			return "", fmt.Errorf("branch %q not found", branch)
		}
		return "", err
	}
	if out.Object.SHA == "" {
		return "", fmt.Errorf("branch %q has no commit", branch)
	}
	return out.Object.SHA, nil
}

func (c *Client) GetCommit(ctx context.Context, sha string) (*Commit, error) {
	var out struct {
		SHA     string `json:"sha"`
		Message string `json:"message"`
		Tree    struct {
			SHA string `json:"sha"`
		} `json:"tree"`
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
		Author    identJSON `json:"author"`
		Committer identJSON `json:"committer"`
	}
	if err := c.do(ctx, http.MethodGet, "/git/commits/"+sha, nil, &out); err != nil {
		return nil, err
	}
	cim := &Commit{
		SHA:       out.SHA,
		Message:   out.Message,
		Tree:      out.Tree.SHA,
		Author:    out.Author.identity(),
		Committer: out.Committer.identity(),
	}
	for _, p := range out.Parents {
		cim.Parents = append(cim.Parents, p.SHA)
	}
	return cim, nil
}

type identJSON struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	Date  string `json:"date"`
}

func (i identJSON) identity() Identity {
	t, _ := time.Parse(time.RFC3339, i.Date)
	return Identity{Name: i.Name, Email: i.Email, Date: t}
}

func (c *Client) GetTree(ctx context.Context, sha string) ([]TreeEntry, error) {
	var out struct {
		SHA       string      `json:"sha"`
		Tree      []TreeEntry `json:"tree"`
		Truncated bool        `json:"truncated"`
	}
	if err := c.do(ctx, http.MethodGet, "/git/trees/"+sha+"?recursive=1", nil, &out); err != nil {
		return nil, err
	}
	if out.Truncated {
		return nil, ErrTruncated
	}
	return out.Tree, nil
}

func (c *Client) GetBlob(ctx context.Context, sha string) ([]byte, error) {
	var out struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		SHA      string `json:"sha"`
	}
	if err := c.do(ctx, http.MethodGet, "/git/blobs/"+sha, nil, &out); err != nil {
		return nil, err
	}
	var data []byte
	var err error
	if strings.EqualFold(out.Encoding, "base64") {
		data, err = base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
	} else {
		data = []byte(out.Content)
	}
	if err != nil {
		return nil, err
	}
	if gitobj.BlobHash(data) != sha {
		return nil, fmt.Errorf("%w: %s", ErrBadBlob, sha)
	}
	return data, nil
}

func (c *Client) CreateBlob(ctx context.Context, data []byte) (string, error) {
	var out struct {
		SHA string `json:"sha"`
	}
	req := map[string]string{
		"content":  base64.StdEncoding.EncodeToString(data),
		"encoding": "base64",
	}
	if err := c.do(ctx, http.MethodPost, "/git/blobs", req, &out); err != nil {
		return "", err
	}
	if out.SHA == "" {
		return "", errors.New("create blob: empty response")
	}
	if want := gitobj.BlobHash(data); out.SHA != want {
		return "", fmt.Errorf("create blob: server returned %s, expected %s", out.SHA, want)
	}
	return out.SHA, nil
}

func (c *Client) CreateTree(ctx context.Context, base string, changes []Change) (string, error) {
	type ent struct {
		Path string  `json:"path"`
		Mode string  `json:"mode"`
		Type string  `json:"type"`
		SHA  *string `json:"sha"`
	}
	body := map[string]any{}
	if base != "" {
		body["base_tree"] = base
	}
	list := make([]ent, 0, len(changes))
	for _, ch := range changes {
		e := ent{Path: ch.Path, Mode: ch.Mode, Type: ch.Type}
		if ch.Delete {
			e.SHA = nil
			if e.Mode == "" {
				e.Mode = "100644"
			}
			if e.Type == "" {
				e.Type = "blob"
			}
		} else {
			s := ch.SHA
			e.SHA = &s
		}
		list = append(list, e)
	}
	body["tree"] = list
	var out struct {
		SHA string `json:"sha"`
	}
	if err := c.do(ctx, http.MethodPost, "/git/trees", body, &out); err != nil {
		return "", err
	}
	if out.SHA == "" {
		return "", errors.New("create tree: empty response")
	}
	return out.SHA, nil
}

func (c *Client) CreateCommit(ctx context.Context, message, tree string, parents []string, id Identity) (string, error) {
	date := id.Date
	if date.IsZero() {
		date = time.Now().UTC()
	}
	person := map[string]string{
		"name":  id.Name,
		"email": id.Email,
		"date":  date.Format(time.RFC3339),
	}
	body := map[string]any{
		"message":   message,
		"tree":      tree,
		"parents":   parents,
		"author":    person,
		"committer": person,
	}
	var out struct {
		SHA string `json:"sha"`
	}
	if err := c.do(ctx, http.MethodPost, "/git/commits", body, &out); err != nil {
		return "", err
	}
	if out.SHA == "" {
		return "", errors.New("create commit: empty response")
	}
	return out.SHA, nil
}

func (c *Client) UpdateRef(ctx context.Context, branch, sha string) error {
	path := "/git/refs/heads/" + escapeBranch(branch)
	body := map[string]any{"sha": sha, "force": false}
	return c.do(ctx, http.MethodPatch, path, body, nil)
}

func (c *Client) Log(ctx context.Context, branch string, limit int) ([]Commit, error) {
	if limit <= 0 {
		limit = 30
	}
	var all []Commit
	page := 1
	for len(all) < limit {
		q := url.Values{}
		q.Set("sha", branch)
		q.Set("per_page", "100")
		q.Set("page", strconv.Itoa(page))
		var out []struct {
			SHA    string `json:"sha"`
			Commit struct {
				Message   string    `json:"message"`
				Author    identJSON `json:"author"`
				Committer identJSON `json:"committer"`
				Tree      struct {
					SHA string `json:"sha"`
				} `json:"tree"`
			} `json:"commit"`
			Parents []struct {
				SHA string `json:"sha"`
			} `json:"parents"`
		}
		if err := c.do(ctx, http.MethodGet, "/commits?"+q.Encode(), nil, &out); err != nil {
			return nil, err
		}
		if len(out) == 0 {
			break
		}
		for _, item := range out {
			cm := Commit{
				SHA:       item.SHA,
				Message:   item.Commit.Message,
				Tree:      item.Commit.Tree.SHA,
				Author:    item.Commit.Author.identity(),
				Committer: item.Commit.Committer.identity(),
			}
			for _, p := range item.Parents {
				cm.Parents = append(cm.Parents, p.SHA)
			}
			all = append(all, cm)
			if len(all) >= limit {
				break
			}
		}
		if len(out) < 100 {
			break
		}
		page++
	}
	return all, nil
}

func (c *Client) CommitFiles(ctx context.Context, sha string) ([]File, error) {
	var out struct {
		Files []struct {
			Filename string `json:"filename"`
			Status   string `json:"status"`
		} `json:"files"`
	}
	if err := c.do(ctx, http.MethodGet, "/commits/"+sha, nil, &out); err != nil {
		return nil, err
	}
	files := make([]File, 0, len(out.Files))
	for _, f := range out.Files {
		files = append(files, File{Filename: f.Filename, Status: f.Status})
	}
	return files, nil
}

// ResolveRevision resolves "HEAD", a branch name, or a 40-hex SHA.
func (c *Client) ResolveRevision(ctx context.Context, branch, spec string) (string, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" || strings.EqualFold(spec, "HEAD") {
		return c.Head(ctx, branch)
	}
	if len(spec) == 40 {
		return spec, nil
	}
	if sha, err := c.Head(ctx, spec); err == nil {
		return sha, nil
	}
	return "", fmt.Errorf("cannot resolve revision %q", spec)
}
