package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	_ "golang.org/x/image/webp"
)

const marvelSite = "https://www.marvelcomicsapp.com"

var marvelPath = regexp.MustCompile("^/(series|issues|viewer)/([1-9][0-9]*)/?$")

type marvelClient struct {
	http                  *http.Client
	device, token, cookie string
	delay                 time.Duration
	next                  time.Time
}

// Space both catalog and image requests, including failed attempts.
func (c *marvelClient) do(req *http.Request) (*http.Response, error) {
	time.Sleep(time.Until(c.next))
	defer func() { c.next = time.Now().Add(c.delay) }()
	return c.http.Do(req)
}

func (c *marvelClient) get(path string, dest any) error {

	req, err := http.NewRequest("GET", marvelSite+"/api/v1/"+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("D-Comics-Client-Platform", "Web")
	req.Header.Set("D-Comics-Device-Name", "webtoon-dl")
	req.Header.Set("D-Comics-Timezone", "UTC")
	req.Header.Set("Accept-Language", "en")
	req.Header.Set("D-Comics-Device-Id", c.device)
	if strings.HasPrefix(path, "viewer/issues/") {
		if c.cookie != "" {
			req.Header.Set("Cookie", c.cookie)
		}
		req.Header.Set("Referer", marvelSite+"/viewer/"+strings.TrimPrefix(path, "viewer/issues/"))
		if c.token != "" {
			req.Header.Set("D-Comics-Token", c.token)
		}
	}
	res, err := c.do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == 401 {
		return fmt.Errorf("Marvel sign-in required or expired (check MARVEL_TOKEN, MARVEL_DEVICE_ID and MARVEL_COOKIE)")
	}
	if res.StatusCode == http.StatusForbidden {
		return fmt.Errorf("Marvel denied access (403). Stopping. Check the signed-in reader before continuing.")
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("Marvel %s: %s", path, res.Status)
	}
	if token := res.Header.Get("D-Comics-New-Token"); token != "" {
		c.token = token
	}
	var body struct {
		Success bool
		Data    json.RawMessage
		Error   struct{ Code string }
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return err
	}
	if !body.Success {
		return fmt.Errorf("Marvel %s: %s", path, body.Error.Code)
	}
	return json.Unmarshal(body.Data, dest)
}

type marvelIssue struct {
	IssueID                          int
	Title, IssueNumber, ThumbnailURL string
}

func (c *marvelClient) issues(kind, id string, max int) ([]marvelIssue, error) {
	if kind != "series" {
		var detail struct{ Issue marvelIssue }
		if err := c.get("issues/"+id, &detail); err != nil {
			return nil, err
		}
		if detail.Issue.IssueID <= 0 {
			return nil, fmt.Errorf("missing Marvel issue ID")
		}
		return []marvelIssue{detail.Issue}, nil
	}
	var issues []marvelIssue
	seen := map[int]bool{}
	for len(issues) < max {
		var page struct {
			Issues  []marvelIssue
			HasNext bool
			Offset  int
		}
		path := fmt.Sprintf("series/%s/issues?offset=%d&limit=20&sort=OLDEST", id, len(issues))
		if err := c.get(path, &page); err != nil {
			return nil, err
		}
		if page.Offset != len(issues) || page.HasNext && len(page.Issues) == 0 {
			return nil, fmt.Errorf("invalid Marvel pagination")
		}
		for _, issue := range page.Issues {
			if issue.IssueID <= 0 || seen[issue.IssueID] {
				return nil, fmt.Errorf("invalid or duplicate Marvel issue ID %d", issue.IssueID)
			}
			seen[issue.IssueID] = true
			issues = append(issues, issue)
		}
		if !page.HasNext {
			break
		}
	}
	return issues, nil
}

type marvelPages struct{ Pages []struct{ ImageURL string } }

func (c *marvelClient) pages(id int) ([]string, error) {
	var data struct {
		Horizontal, Vertical marvelPages
		ImageTokenEnabled    bool
		ImageToken           string
	}
	if err := c.get(fmt.Sprintf("viewer/issues/%d", id), &data); err != nil {
		return nil, err
	}
	pages := data.Horizontal.Pages
	if len(pages) == 0 {
		pages = data.Vertical.Pages
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("Marvel returned no readable pages")
	}
	var links []string
	for _, page := range pages {
		link := page.ImageURL
		if data.ImageTokenEnabled {
			if data.ImageToken == "" {
				return nil, fmt.Errorf("missing Marvel image token")
			}
			u, err := url.Parse(link)
			if err != nil {
				return nil, fmt.Errorf("invalid Marvel image URL")
			}
			if u.RawQuery != "" {
				u.RawQuery += "&"
			}
			u.RawQuery += "__token__=" + data.ImageToken
			link = u.String()
		}
		links = append(links, link)
	}
	return links, nil
}

func (c *marvelClient) addPage(file ComicFile, link string) error {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return fmt.Errorf("invalid Marvel image URL")
	}
	req, err := http.NewRequest("GET", link, nil)
	if err != nil {
		return fmt.Errorf("invalid image request")
	}
	req.Header.Set("Referer", marvelSite+"/")
	res, err := c.do(req)
	if err != nil {
		return fmt.Errorf("Marvel image request failed")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("Marvel image: %s", res.Status)
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	_, ext, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return err
	}
	if ext == "webp" {
		img, _, err := image.Decode(bytes.NewReader(b))
		if err != nil {
			return err
		}
		var buf bytes.Buffer
		rgba := image.NewRGBA(img.Bounds())
		draw.Draw(rgba, rgba.Bounds(), img, img.Bounds().Min, draw.Src)
		if err := png.Encode(&buf, rgba); err != nil {
			return err
		}
		b, ext = buf.Bytes(), "png"
	}
	if ext == "jpeg" {
		ext = "jpg"
	}
	return file.addImage(b, ext)
}

func runMarvel(o Opts, path string) error {
	m := marvelPath.FindStringSubmatch(path)
	if m == nil {
		return fmt.Errorf("expected /series/ID, /issues/ID or /viewer/ID")
	}
	if o.format != "pdf" && o.format != "cbz" {
		return fmt.Errorf("expected pdf or cbz")
	}
	c := marvelClient{http: &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, delay: time.Duration(o.delayMs) * time.Millisecond, device: os.Getenv("MARVEL_DEVICE_ID")}
	if !o.list && !o.covers {
		c.token = os.Getenv("MARVEL_TOKEN")
		c.cookie = os.Getenv("MARVEL_COOKIE")
	}
	if c.device == "" {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return err
		}
		b[6] = b[6]&15 | 64
		b[8] = b[8]&63 | 128
		c.device = fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	}
	issues, err := c.issues(m[1], m[2], o.maxEp)
	if err != nil {
		return err
	}
	start := o.minEp - 1
	if start < 0 {
		start = 0
	}
	end := len(issues)
	if end > o.maxEp {
		end = o.maxEp
	}
	if m[1] != "series" {
		start, end = 0, 1
	}
	if start >= end {
		return fmt.Errorf("no Marvel issues in requested range")
	}
	if o.list {
		for i := start; i < end; i++ {
			v := issues[i]
			title := v.Title
			if !strings.HasSuffix(title, v.IssueNumber) {
				title += " " + v.IssueNumber
			}
			fmt.Printf("%d\t%s\t%s/issues/%d\n", i+1, title, marvelSite, v.IssueID)
		}
		return nil
	}
	prefix := "marvel-" + m[1] + "-" + m[2]
	if o.covers {
		prefix += "-covers"
	}
	for start < end {
		stop := end
		if o.epsPerFile < end-start {
			stop = start + o.epsPerFile
		}
		file := getComicFile(o.format)
		for _, v := range issues[start:stop] {
			links := []string{v.ThumbnailURL}
			if !o.covers {
				links, err = c.pages(v.IssueID)
				if err != nil {
					return fmt.Errorf("issue %d: %w", v.IssueID, err)
				}
			}
			for j, link := range links {
				if err := c.addPage(file, link); err != nil {
					return fmt.Errorf("issue %d page %d: %w", v.IssueID, j+1, err)
				}
			}
		}
		name := fmt.Sprintf("%s-%d-%d.%s", prefix, start+1, stop, o.format)
		if err := file.save(name); err != nil {
			return err
		}
		fmt.Println("saved", name)
		start = stop
	}
	return nil
}
