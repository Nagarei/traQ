package ogpparser

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dyatlov/go-opengraph/opengraph/types/image"
	"github.com/dyatlov/go-opengraph/opengraph/types/video"
	"golang.org/x/sync/singleflight"
)

const (
	twitterGraphQLEndpoint   = "https://api.x.com/graphql"
	twitterGuestTokenURL     = "https://api.x.com/1.1/guest/activate.json"
	maxTwitterBundleCount    = 32
	twitterBundleBodySize    = 1 << 20
	twitterBundleScanTimeout = 12 * time.Second
)

var (
	twitterBearerTokenPattern      = regexp.MustCompile(`"Authorization"\s*:\s*"Bearer ([^"]+)"`)
	twitterBundleURLPattern        = regexp.MustCompile(`https://abs\.twimg\.com/x-web/x-web/assets/[A-Za-z0-9_.-]+\.js`)
	twitterTweetDetailID           = regexp.MustCompile("params:\\s*\\{\\s*id:\\s*`([^`]+)`\\s*,\\s*metadata:\\s*\\{\\s*\\}\\s*,\\s*name:\\s*`TweetDetail`\\s*,\\s*operationKind:\\s*`query`")
	twitterTweetDetailQueryIDs     sync.Map
	twitterGuestTokens             sync.Map
	twitterTweetDetailQueryIDGroup singleflight.Group
	twitterGuestTokenGroup         singleflight.Group
)

type twitterGuestToken struct {
	value     string
	expiresAt time.Time
}

func (p *Parser) fetchTwitterTweetMedia(statusURL, pageURL string) ([]*image.Image, []*video.Video, error) {
	page, err := p.fetchTwitterPage(pageURL)
	if err != nil {
		return nil, nil, err
	}

	match := twitterBearerTokenPattern.FindStringSubmatch(page)
	if len(match) != 2 {
		return nil, nil, errors.New("X page did not contain a public bearer token")
	}
	bearerToken := match[1]

	queryID, err := p.twitterTweetDetailQueryID(page)
	if err != nil {
		return nil, nil, err
	}

	guestToken, err := p.twitterGuestToken(bearerToken)
	if err != nil {
		return nil, nil, err
	}

	tweetURL, err := url.Parse(statusURL)
	if err != nil {
		return nil, nil, err
	}
	tweetMatch := twitterStatusPath.FindStringSubmatch(tweetURL.EscapedPath())
	if len(tweetMatch) != 3 {
		return nil, nil, errors.New("invalid X status URL")
	}

	variables, err := json.Marshal(map[string]any{
		"tweetId":        tweetMatch[2],
		"focalTweetId":   tweetMatch[2],
		"withFocalTweet": true,
		"__relay_internal__pv__xclientsfeaturesappviewerisloggedinrelayprovider":                                  false,
		"__relay_internal__pv__xclientsfeaturestweetcomponentssupplementaryframeenabledrelayprovider":             false,
		"__relay_internal__pv__replydownvoteenabledrelayprovider":                                                 false,
		"__relay_internal__pv__xclientsfeaturestweetcomponentspostctapostctafetchenabledrelayprovider":            false,
		"__relay_internal__pv__xclientsfeaturestweetcomponentsgrokanalyzepostrelayprovider":                       false,
		"__relay_internal__pv__xclientsfeaturestranslationgroktranslatedpostenabledrelayprovider":                 false,
		"__relay_internal__pv__xclientsfeaturestranslationnoteautotranslationenabledrelayprovider":                false,
		"__relay_internal__pv__brandpartnerlabelenabledrelayprovider":                                             false,
		"__relay_internal__pv__brandpartnerreviewenabledrelayprovider":                                            false,
		"__relay_internal__pv__xclientsfeaturestweetcomponentsmediavideochaptersfetchenabledrelayprovider":        false,
		"__relay_internal__pv__brandpartnertaggingenabledrelayprovider":                                           false,
		"__relay_internal__pv__composerv2enabledrelayprovider":                                                    false,
		"__relay_internal__pv__xclientsfeaturestweetliveeventpostcontextliveeventpostcontextenabledrelayprovider": false,
		"__relay_internal__pv__xclientsfeaturestweetsportspostcontextenabledrelayprovider":                        false,
		"__relay_internal__pv__timelineuserbioautotranslationrelayprovider":                                       false,
		"withCommunity":          false,
		"includePromotedContent": false,
		"withVoice":              false,
		"with_rux_injections":    false,
		"rankingMode":            "Relevance",
	})
	if err != nil {
		return nil, nil, err
	}

	query := url.Values{
		"variables": {string(variables)},
	}
	requestURL := twitterGraphQLEndpoint + "/" + url.PathEscape(queryID) + "/TweetDetail?" + query.Encode()
	req, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	req.Header.Set("x-guest-token", guestToken)
	req.Header.Set("x-twitter-active-user", "yes")
	req.Header.Set("x-twitter-client-language", "en")

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, errors.New("X TweetDetail request failed with status " + strconv.Itoa(resp.StatusCode))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodySize+1))
	if err != nil {
		return nil, nil, err
	}
	if len(body) > maxBodySize {
		return nil, nil, errors.New("X TweetDetail response exceeded size limit")
	}

	var response any
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, nil, err
	}
	images, videos := twitterMediaFromGraphQL(response)
	if len(images) == 0 && len(videos) == 0 {
		return nil, nil, errors.New("X TweetDetail response contained no media URLs")
	}
	return images, videos, nil
}

func (p *Parser) fetchTwitterPage(pageURL string) (string, error) {
	u, err := url.Parse(pageURL)
	if err != nil || u.Scheme != "https" || !isTwitterHost(normalizeHostname(u.Hostname())) {
		return "", errors.New("invalid X media page URL")
	}

	req, err := http.NewRequest(http.MethodGet, pageURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errors.New("X media page request failed with status " + strconv.Itoa(resp.StatusCode))
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		return "", errors.New("X media page was not HTML")
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodySize+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxBodySize {
		return "", errors.New("X media page exceeded size limit")
	}
	return string(body), nil
}

func (p *Parser) twitterTweetDetailQueryID(page string) (string, error) {
	bundles := twitterBundleURLPattern.FindAllString(page, maxTwitterBundleCount)
	if len(bundles) == 0 {
		return "", errors.New("X page did not contain JavaScript bundle URLs")
	}

	key := strings.Join(bundles, "\n")
	if cached, ok := twitterTweetDetailQueryIDs.Load(key); ok {
		return cached.(string), nil
	}
	value, err, _ := twitterTweetDetailQueryIDGroup.Do(key, func() (any, error) {
		if cached, ok := twitterTweetDetailQueryIDs.Load(key); ok {
			return cached.(string), nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), twitterBundleScanTimeout)
		defer cancel()

		jobs := make(chan string, len(bundles))
		for _, bundleURL := range bundles {
			jobs <- bundleURL
		}
		close(jobs)

		result := make(chan string, 1)
		var workers sync.WaitGroup
		for range min(6, len(bundles)) {
			workers.Add(1)
			go func() {
				defer workers.Done()
				for {
					select {
					case <-ctx.Done():
						return
					case bundleURL, ok := <-jobs:
						if !ok {
							return
						}
						bundle, err := p.fetchTwitterBundle(ctx, bundleURL)
						if err != nil {
							continue
						}
						match := twitterTweetDetailID.FindSubmatch(bundle)
						if len(match) == 2 {
							select {
							case result <- string(match[1]):
								cancel()
							default:
							}
							return
						}
					}
				}
			}()
		}
		workers.Wait()

		select {
		case queryID := <-result:
			twitterTweetDetailQueryIDs.Store(key, queryID)
			return queryID, nil
		default:
			return "", errors.New("TweetDetail operation ID not found in X JavaScript bundles")
		}
	})
	if err != nil {
		return "", err
	}
	queryID, ok := value.(string)
	if !ok || queryID == "" {
		return "", errors.New("invalid TweetDetail operation ID")
	}
	return queryID, nil
}

func (p *Parser) fetchTwitterBundle(ctx context.Context, bundleURL string) ([]byte, error) {
	u, err := url.Parse(bundleURL)
	if err != nil || u.Scheme != "https" || u.Host != "abs.twimg.com" {
		return nil, errors.New("invalid X JavaScript bundle URL")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, bundleURL, nil)
	if err != nil {
		return nil, err
	}
	client := *p.client
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || req.URL.Scheme != "https" ||
			req.URL.Hostname() != "abs.twimg.com" || (req.URL.Port() != "" && req.URL.Port() != "443") {
			return http.ErrUseLastResponse
		}
		return nil
	}

	resp, err := client.Do(req)
	if resp != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("X JavaScript bundle request failed with status " + strconv.Itoa(resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, twitterBundleBodySize+1))
	if err != nil {
		return nil, err
	}
	if len(body) > twitterBundleBodySize {
		return nil, errors.New("X JavaScript bundle exceeded size limit")
	}
	return body, nil
}

func (p *Parser) twitterGuestToken(bearerToken string) (string, error) {
	if cached, ok := twitterGuestTokens.Load(bearerToken); ok {
		entry := cached.(twitterGuestToken)
		if time.Now().Before(entry.expiresAt) {
			return entry.value, nil
		}
	}

	value, err, _ := twitterGuestTokenGroup.Do(bearerToken, func() (any, error) {
		if cached, ok := twitterGuestTokens.Load(bearerToken); ok {
			entry := cached.(twitterGuestToken)
			if time.Now().Before(entry.expiresAt) {
				return entry.value, nil
			}
		}

		req, err := http.NewRequest(http.MethodPost, twitterGuestTokenURL, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+bearerToken)
		resp, err := p.client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", errors.New("X guest token request failed with status " + strconv.Itoa(resp.StatusCode))
		}

		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodySize+1))
		if err != nil {
			return "", err
		}
		if len(body) > maxBodySize {
			return "", errors.New("X guest token response exceeded size limit")
		}
		var result struct {
			GuestToken string `json:"guest_token"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			return "", err
		}
		if result.GuestToken == "" {
			return "", errors.New("X guest token response contained no token")
		}
		twitterGuestTokens.Store(bearerToken, twitterGuestToken{
			value:     result.GuestToken,
			expiresAt: time.Now().Add(30 * time.Minute),
		})
		return result.GuestToken, nil
	})
	if err != nil {
		return "", err
	}
	token, ok := value.(string)
	if !ok || token == "" {
		return "", errors.New("invalid X guest token")
	}
	return token, nil
}

func twitterMediaFromGraphQL(response any) ([]*image.Image, []*video.Video) {
	var images []*image.Image
	var videos []*video.Video
	seen := make(map[string]struct{})

	var visit func(any)
	visit = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			mediaURL, _ := value["media_url_https"].(string)
			mediaType, _ := value["type"].(string)
			if mediaURL != "" && (mediaType == "photo" || mediaType == "video" || mediaType == "animated_gif") {
				if _, exists := seen[mediaURL]; !exists {
					width, height := twitterMediaDimensions(value)
					if mediaType == "photo" {
						images = append(images, &image.Image{URL: mediaURL, Width: width, Height: height})
						seen[mediaURL] = struct{}{}
					} else if videoURL := twitterVideoVariant(value); videoURL != "" {
						videos = append(videos, &video.Video{
							URL:       videoURL,
							SecureURL: videoURL,
							Type:      "video/mp4",
							Width:     width,
							Height:    height,
						})
						seen[mediaURL] = struct{}{}
					}
				}
			}
			for _, child := range value {
				visit(child)
			}
		case []any:
			for _, child := range value {
				visit(child)
			}
		}
	}
	visit(response)
	return images, videos
}

func twitterMediaDimensions(media map[string]any) (uint64, uint64) {
	info, _ := media["original_info"].(map[string]any)
	width, _ := info["width"].(float64)
	height, _ := info["height"].(float64)
	if width < 0 || height < 0 {
		return 0, 0
	}
	return uint64(width), uint64(height)
}

func twitterVideoVariant(media map[string]any) string {
	videoInfo, _ := media["video_info"].(map[string]any)
	variants, _ := videoInfo["variants"].([]any)
	var bestURL string
	bestBitrate := -1
	for _, value := range variants {
		variant, _ := value.(map[string]any)
		contentType, _ := variant["content_type"].(string)
		variantURL, _ := variant["url"].(string)
		if contentType != "video/mp4" || variantURL == "" {
			continue
		}
		bitrate, _ := variant["bitrate"].(float64)
		if bestURL == "" || int(bitrate) > bestBitrate {
			bestURL = variantURL
			bestBitrate = int(bitrate)
		}
	}
	return bestURL
}
