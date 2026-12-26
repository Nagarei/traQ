package ogpparser

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/dyatlov/go-opengraph/opengraph"
	"github.com/dyatlov/go-opengraph/opengraph/types/image"
	"github.com/dyatlov/go-opengraph/opengraph/types/video"
	"go.uber.org/zap"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/traPtitech/traQ/utils/jsonutil"
)

var errTwitterPostNotFound = errors.New("post not found on X")

var twitterStatusPath = regexp.MustCompile("(?i)^/([a-z0-9_]{1,15}|i/web)/status(?:es)?/([0-9]+)(?:/|$)")
var twitterMediaPath = regexp.MustCompile(`(?i)/status(?:es)?/[0-9]+/(video|photo)/[0-9]+/?$`)

func isTwitterHost(host string) bool {
	switch host {
	case "x.com", "www.x.com", "mobile.x.com", "m.x.com",
		"twitter.com", "www.twitter.com", "mobile.twitter.com", "m.twitter.com":
		return true
	default:
		return false
	}
}

func (p *Parser) fetchTwitterMeta(u *url.URL) (*opengraph.OpenGraph, *DefaultPageMeta, error) {
	og, meta, err := p.fetchHTML(u)
	if err == nil && hasPreviewContent(og) {
		return og, meta, nil
	}

	statusURL := twitterStatusURL(u)
	if statusURL == "" {
		return og, meta, err
	}

	embed, embedErr := p.fetchTwitterOEmbed(statusURL)
	if embedErr == nil {
		if meta == nil {
			meta = &DefaultPageMeta{}
		}

		meta.URL = statusURL
		if embed.Title == "" {
			embed.Title = meta.Title
		}

		return embed, meta, nil
	}

	// 存在しない投稿でも HTML は 200 を返すことがある
	if embedErr == errTwitterPostNotFound {
		return nil, nil, ErrClient
	}

	if err == nil {
		meta.RetrySoon = true
		return og, meta, nil
	}

	if err == ErrServer || embedErr == ErrServer {
		return nil, nil, ErrServer
	}

	if err == ErrClient && embedErr == ErrClient {
		return nil, nil, ErrClient
	}

	return nil, nil, ErrTemporary
}

func hasPreviewContent(og *opengraph.OpenGraph) bool {
	return og.Title != "" || og.Description != "" || len(og.Images) > 0 || len(og.Videos) > 0
}

func twitterStatusURL(u *url.URL) string {
	if (u.Scheme != "https" || (u.Port() != "" && u.Port() != "443")) &&
		(u.Scheme != "http" || (u.Port() != "" && u.Port() != "80")) {
		return ""
	}

	match := twitterStatusPath.FindStringSubmatch(u.EscapedPath())
	if match == nil {
		return ""
	}

	user := match[1]
	if strings.EqualFold(user, "i/web") {
		user = "i"
	}

	return "https://x.com/" + user + "/status/" + match[2]
}

func (p *Parser) fetchTwitterOEmbed(statusURL string) (*opengraph.OpenGraph, error) {
	query := url.Values{
		"url":         {statusURL},
		"omit_script": {"true"},
		"hide_thread": {"true"},
	}

	resp, err := p.client.Get("https://publish.x.com/oembed?" + query.Encode())
	if err != nil {
		return nil, ErrNetwork
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, errTwitterPostNotFound
	}

	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return nil, ErrServer
	}

	if resp.StatusCode != http.StatusOK {
		return nil, ErrClient
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodySize+1))
	if err != nil {
		return nil, ErrNetwork
	}

	var data struct {
		AuthorName string `json:"author_name"`
		HTML       string `json:"html"`
	}

	if len(body) > maxBodySize || jsonutil.Unmarshal(body, &data) != nil {
		return nil, ErrParse
	}

	text := twitterPostText(data.HTML)
	if text == "" && data.AuthorName == "" {
		return nil, ErrParse
	}

	og := &opengraph.OpenGraph{
		Type:        "article",
		Title:       data.AuthorName,
		SiteName:    "X",
		Description: text,
		URL:         statusURL,
	}
	if picURL := twitterPostPicURL(data.HTML); picURL != "" {
		mediaURL, err := p.resolveTwitterPicURL(picURL)
		if err != nil {
			p.logger.Warn("failed to resolve X pic URL", zap.String("url", picURL), zap.Error(err))
		}

		mediaPath := []string(nil)
		if mediaURL != nil {
			mediaPath = twitterMediaPath.FindStringSubmatch(mediaURL.Path)
		}
		if len(mediaPath) > 1 && strings.EqualFold(mediaPath[1], "video") {
			og.Videos = []*video.Video{{
				URL:       mediaURL.String(),
				SecureURL: mediaURL.String(),
				Type:      "text/html",
			}}
		} else {
			og.Images = []*image.Image{{URL: picURL}}
		}
	}

	return og, nil
}

func (p *Parser) resolveTwitterPicURL(picURL string) (*url.URL, error) {
	req, err := http.NewRequest(http.MethodHead, picURL, nil)
	if err != nil {
		return nil, err
	}

	client := *p.client
	var redirectURL *url.URL
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if req.URL.Scheme != "https" || (req.URL.Port() != "" && req.URL.Port() != "443") ||
			req.URL.User != nil || !isTwitterHost(normalizeHostname(req.URL.Hostname())) {
			return http.ErrUseLastResponse
		}
		redirectURL = new(url.URL)
		*redirectURL = *req.URL
		return nil
	}

	resp, err := client.Do(req)
	if resp != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, errors.New("pic URL did not resolve successfully")
	}
	if redirectURL != nil {
		return redirectURL, nil
	}
	if resp.Request == nil {
		return nil, errors.New("pic URL response has no request URL")
	}

	return resp.Request.URL, nil
}

func twitterPostPicURL(embed string) string {
	z := html.NewTokenizer(strings.NewReader(embed))
	inAnchor := false
	var anchorText strings.Builder

	for {
		switch z.Next() {
		case html.ErrorToken:
			return ""
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			if atom.Lookup(name) == atom.A {
				inAnchor = true
				anchorText.Reset()
			}
		case html.TextToken:
			if inAnchor {
				anchorText.Write(z.Text())
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			if atom.Lookup(name) == atom.A {
				linkText := strings.TrimSpace(anchorText.String())
				if strings.HasPrefix(linkText, "pic.twitter.com/") || strings.HasPrefix(linkText, "pic.x.com/") {
					return "https://" + linkText
				}
				inAnchor = false
			}
		}
	}
}

func twitterPostText(embed string) string {
	z := html.NewTokenizer(strings.NewReader(embed))
	var text strings.Builder
	inParagraph := false

	for {
		switch z.Next() {
		case html.ErrorToken:
			return strings.TrimSpace(text.String())
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			switch atom.Lookup(name) {
			case atom.P:
				inParagraph = true
			case atom.Br:
				if inParagraph {
					text.WriteByte('\n')
				}
			}
		case html.TextToken:
			if inParagraph {
				text.Write(z.Text())
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			if atom.Lookup(name) == atom.P {
				return strings.TrimSpace(text.String())
			}
		}
	}
}
