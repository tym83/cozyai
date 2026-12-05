package connectors

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"time"

	"github.com/koltyakov/gosip/api"
)

// Discover uses the library's indexed numeric item ID, not a remote next URL.
// Restarting from the last committed ID avoids expiring server-side cursors.
func (s *SharePoint) Discover(ctx context.Context, after string, limit int) ([]Reference, string, error) {
	if limit < 1 || limit > 1000 {
		return nil, "", ErrSourceUnavailable
	}
	id := 0
	if after != "" {
		var err error
		id, err = confluenceID(after)
		if err != nil {
			return nil, "", ErrSourceUnavailable
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	count := min(limit, 250)
	query := url.Values{"$expand": {"File"}, "$select": {"Id,FileSystemObjectType,File/ETag,File/Name,File/Length,File/Exists"}, "$orderby": {"Id asc"}, "$filter": {"Id gt " + strconv.Itoa(id)}, "$top": {strconv.Itoa(count)}}
	data, err := api.NewHTTPClient(s.reader).Get(s.endpoint+"?"+query.Encode(), sharePointRequest(ctx))
	if err != nil {
		return nil, "", ErrSourceUnavailable
	}
	var result struct {
		Items []sharePointItem `json:"value"`
	}
	if json.Unmarshal(data, &result) != nil || result.Items == nil || len(result.Items) > count {
		return nil, "", ErrSourceUnavailable
	}
	refs := make([]Reference, 0, len(result.Items))
	for _, item := range result.Items {
		if item.ID <= id {
			return nil, "", ErrSourceUnavailable
		}
		id = item.ID
		if item.ObjectType == 1 {
			continue
		}
		if item.ObjectType != 0 || !item.File.Exists || item.File.ETag == "" || len(item.File.ETag) > 1024 {
			return nil, "", ErrSourceUnavailable
		}
		refs = append(refs, Reference{Key: confluenceKey(strconv.Itoa(id)), Revision: item.File.ETag})
	}
	if len(result.Items) == 0 {
		return refs, "", nil
	}
	return refs, confluenceKey(strconv.Itoa(id)), nil
}
