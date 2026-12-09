package updater

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// Repo 发布所在的 GitHub 仓库。
const Repo = "genguzzz/restockd"

// maxBinary 下载上限（二进制约 20 MB）。
const maxBinary = 200 << 20

// Release 一个已发布版本。
type Release struct {
	Tag       string    `json:"tag"`
	Name      string    `json:"name"`
	Notes     string    `json:"notes"`
	URL       string    `json:"url"`
	Published time.Time `json:"published"`
}

// Source 发布来源；字段为空时用 GitHub 官方地址（测试里指向 httptest）。
type Source struct {
	Repo   string
	API    string // 默认 https://api.github.com
	Web    string // 默认 https://github.com
	Client *http.Client
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (s Source) repo() string { return or(s.Repo, Repo) }
func (s Source) api() string  { return strings.TrimRight(or(s.API, "https://api.github.com"), "/") }
func (s Source) web() string  { return strings.TrimRight(or(s.Web, "https://github.com"), "/") }

// client 拒绝从 https 跳到 http：二进制的可信度取决于同一路径拿到的 checksums.txt。
func (s Source) client() *http.Client {
	c := http.Client{Timeout: 5 * time.Minute}
	if s.Client != nil {
		c = *s.Client
	}
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return fmt.Errorf("refusing redirect from https to %s", req.URL.Redacted())
		}
		return nil
	}
	return &c
}

func (s Source) get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "restockd-updater")
	resp, err := s.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return resp, nil
}

// Releases 列出正式版本（不含草稿与预发布），新的在前。
func (s Source) Releases(ctx context.Context) ([]Release, error) {
	resp, err := s.get(ctx, fmt.Sprintf("%s/repos/%s/releases?per_page=50", s.api(), s.repo()))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var raw []struct {
		TagName     string    `json:"tag_name"`
		Name        string    `json:"name"`
		Body        string    `json:"body"`
		HTMLURL     string    `json:"html_url"`
		Draft       bool      `json:"draft"`
		Prerelease  bool      `json:"prerelease"`
		PublishedAt time.Time `json:"published_at"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode releases: %w", err)
	}
	var out []Release
	for _, item := range raw {
		if item.Draft || item.Prerelease || !ValidTag(item.TagName) {
			continue
		}
		out = append(out, Release{Tag: item.TagName, Name: item.Name, Notes: item.Body, URL: item.HTMLURL, Published: item.PublishedAt})
	}
	sort.SliceStable(out, func(i, j int) bool { return Newer(out[i].Tag, out[j].Tag) })
	return out, nil
}

// AssetName 某架构的二进制文件名。
func AssetName(arch string) string { return "restockd-linux-" + arch }

func (s Source) assetURL(tag, name string) string {
	return fmt.Sprintf("%s/%s/releases/download/%s/%s", s.web(), s.repo(), tag, name)
}

// checksum 从发布的 checksums.txt 里取 name 的 sha256。
func (s Source) checksum(ctx context.Context, tag, name string) (string, error) {
	resp, err := s.get(ctx, s.assetURL(tag, "checksums.txt"))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			sum := strings.ToLower(fields[0])
			if _, err := hex.DecodeString(sum); err != nil || len(sum) != 64 {
				return "", fmt.Errorf("checksums.txt: bad sha256 for %s", name)
			}
			return sum, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("checksums.txt has no entry for %s", name)
}

// Download 把 tag 版本的 arch 二进制下载到 dst（0755）并校验 sha256；失败时不留下 dst。
func (s Source) Download(ctx context.Context, tag, arch, dst string) error {
	if !ValidTag(tag) {
		return fmt.Errorf("invalid release tag %q", tag)
	}
	name := AssetName(arch)
	want, err := s.checksum(ctx, tag, name)
	if err != nil {
		return err
	}
	resp, err := s.get(ctx, s.assetURL(tag, name))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	file, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(resp.Body, maxBinary+1))
	closeErr := file.Close()
	switch {
	case copyErr != nil:
		err = copyErr
	case closeErr != nil:
		err = closeErr
	case n > maxBinary:
		err = fmt.Errorf("%s is larger than %d bytes", name, maxBinary)
	case hex.EncodeToString(hash.Sum(nil)) != want:
		err = fmt.Errorf("%s sha256 mismatch: checksums.txt says %s", name, want)
	}
	if err != nil {
		os.Remove(dst)
		return err
	}
	return os.Chmod(dst, 0o755)
}
