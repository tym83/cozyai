package connectors

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ctreminiom/go-atlassian/v2/pkg/infra/models"
)

// ErrCursorExpired requests a fenced inventory restart, never deletion of indexed
// documents or renewal of ACL grants. Committed source work remains durable.
var ErrCursorExpired = errors.New("source inventory cursor expired")

const confluencePageLimit = 250

type confluenceCursor struct {
	last, token string
	page        int
}

func decodeConfluenceCursor(raw string) (confluenceCursor, error) {
	cursor := confluenceCursor{last: strings.Repeat("0", 20)}
	if raw == "" {
		return cursor, nil
	}
	parts := strings.Split(raw, ":")
	if len(parts) != 3 || len(parts[0]) != 20 || len(parts[1]) != 10 || len(raw) > 2048 {
		return cursor, ErrSourceUnavailable
	}
	if parts[0] != cursor.last {
		if _, err := confluenceID(parts[0]); err != nil {
			return cursor, ErrSourceUnavailable
		}
	}
	number, err := strconv.Atoi(parts[1])
	if err != nil || number < 1 || number >= 10000 || fmt.Sprintf("%010d", number) != parts[1] {
		return cursor, ErrSourceUnavailable
	}
	token, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !validConfluenceToken(string(token)) {
		return cursor, ErrSourceUnavailable
	}
	return confluenceCursor{last: parts[0], token: string(token), page: number}, nil
}

func validConfluenceToken(value string) bool {
	return len(value) > 0 && len(value) <= 1400 && utf8.ValidString(value) && !strings.ContainsAny(value, "\x00\r\n")
}

func (c *Confluence) nextToken(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	link, err := url.Parse(raw)
	if err != nil || link.User != nil || link.Fragment != "" {
		return "", ErrSourceUnavailable
	}
	base, _ := url.Parse(c.config.Endpoint)
	resolved := base.ResolveReference(link)
	if resolved.Scheme != secureScheme || resolved.Host != base.Host || resolved.Path != "/wiki/api/v2/pages" {
		return "", ErrSourceUnavailable
	}
	query, err := url.ParseQuery(resolved.RawQuery)
	if err != nil || len(query["cursor"]) != 1 || !validConfluenceToken(query.Get("cursor")) {
		return "", ErrSourceUnavailable
	}
	for name, values := range query {
		if len(values) != 1 || !c.validPageOption(name, values[0]) {
			return "", ErrSourceUnavailable
		}
	}
	return query.Get("cursor"), nil
}

func (c *Confluence) validPageOption(name, value string) bool {
	switch name {
	case "cursor":
		return validConfluenceToken(value)
	case "space-id":
		return value == c.config.SpaceID
	case "sort":
		return value == "id"
	case "status":
		return value == confluenceCurrent
	case "limit":
		n, err := strconv.Atoi(value)
		return err == nil && n >= 1 && n <= confluencePageLimit
	default:
		return false
	}
}

func confluenceNextHeader(header string) (string, error) {
	if len(header) > 8192 {
		return "", ErrSourceUnavailable
	}
	next := ""
	for part := range strings.SplitSeq(header, ",") {
		target, parameters, found := strings.Cut(strings.TrimSpace(part), ">")
		if !found {
			if strings.TrimSpace(part) != "" {
				return "", ErrSourceUnavailable
			}
			continue
		}
		for parameter := range strings.SplitSeq(parameters, ";") {
			relation := strings.TrimSpace(parameter)
			if relation == `rel="next"` || relation == "rel=next" {
				if next != "" || !strings.HasPrefix(target, "<") {
					return "", ErrSourceUnavailable
				}
				next = strings.TrimPrefix(target, "<")
			}
		}
	}
	return next, nil
}

// Discover uses ascending numeric IDs and a monotonic composite checkpoint. The
// opaque API token is not followed as a URL and cannot alter source scope. A
// maximum of 10,000 pages bounds malformed/looping source pagination.
func (c *Confluence) Discover(ctx context.Context, raw string, limit int) ([]Reference, string, error) {
	cursor, err := decodeConfluenceCursor(raw)
	if err != nil || limit < 1 || limit > 1000 {
		return nil, "", ErrSourceUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	count := min(limit, confluencePageLimit)
	space, _ := strconv.Atoi(c.config.SpaceID)
	page, response, err := c.reader.Page.Gets(ctx, &models.PageOptionsScheme{SpaceIDs: []int{space}, Sort: "id", Status: []string{confluenceCurrent}}, cursor.token, count)
	if err != nil {
		if raw != "" && response != nil && response.Code == http.StatusBadRequest {
			return nil, "", ErrCursorExpired
		}
		return nil, "", ErrSourceUnavailable
	}
	if page == nil || response == nil || response.Response == nil || response.Code != http.StatusOK || len(page.Results) > count {
		return nil, "", ErrSourceUnavailable
	}
	refs := make([]Reference, 0, len(page.Results))
	for _, item := range page.Results {
		if item == nil || item.SpaceID != c.config.SpaceID || item.Status != confluenceCurrent || item.Version == nil || item.Version.Number < 1 {
			return nil, "", ErrSourceUnavailable
		}
		key := confluenceKey(item.ID)
		if key == "" || key <= cursor.last {
			return nil, "", ErrSourceUnavailable
		}
		refs = append(refs, Reference{Key: key, Revision: strconv.Itoa(item.Version.Number)})
		cursor.last = key
	}
	next, err := c.continuation(page, response)
	if err != nil {
		return nil, "", err
	}
	if next == "" {
		return refs, "", nil
	}
	if next == cursor.token || cursor.page+1 >= 10000 {
		return nil, "", ErrSourceUnavailable
	}
	return refs, fmt.Sprintf("%s:%010d:%s", cursor.last, cursor.page+1, base64.RawURLEncoding.EncodeToString([]byte(next))), nil
}

func (c *Confluence) continuation(page *models.PageChunkScheme, response *models.ResponseScheme) (string, error) {
	bodyNext := ""
	if page.Links != nil {
		bodyNext = page.Links.Next
	}
	headerNext, err := confluenceNextHeader(strings.Join(response.Header.Values("Link"), ","))
	if err != nil {
		return "", err
	}
	bodyToken, err := c.nextToken(bodyNext)
	if err != nil {
		return "", err
	}
	headerToken, err := c.nextToken(headerNext)
	if err != nil || (bodyToken != "" && headerToken != "" && bodyToken != headerToken) {
		return "", ErrSourceUnavailable
	}
	if bodyToken != "" {
		return bodyToken, nil
	}
	return headerToken, nil
}
