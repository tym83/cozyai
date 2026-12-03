package agents

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const accessTokenType = "urn:ietf:params:oauth:token-type:access_token"

type Exchanger interface {
	Exchange(context.Context, string, string, string) (string, error)
}

// TokenExchange uses RFC 8693 delegation. The bank STS must enforce may_act,
// audience and scope restrictions for this confidential gateway client.
// ActorToken is a short-lived workload token loaded from a rotating Secret.
type TokenExchange struct {
	URL, ClientID, ClientSecret, ActorToken string
	Client                                  *http.Client
}

func (x TokenExchange) Exchange(ctx context.Context, subject, audience, scope string) (string, error) {
	if secureURL(x.URL) != nil || subject == "" || audience == "" || x.ActorToken == "" || x.ClientID == "" || x.ClientSecret == "" {
		return "", ErrDenied
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "subject_token": {subject}, "subject_token_type": {accessTokenType}, "actor_token": {x.ActorToken}, "actor_token_type": {accessTokenType}, "requested_token_type": {accessTokenType}, "audience": {audience}, "scope": {scope}}
	req, err := http.NewRequestWithContext(ctx, "POST", x.URL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(x.ClientID), url.QueryEscape(x.ClientSecret))
	c := x.Client
	if c == nil {
		c = HTTPClient()
	}
	copyClient := *c
	copyClient.CheckRedirect = HTTPClient().CheckRedirect
	res, err := copyClient.Do(req)
	if err != nil {
		return "", ErrUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", ErrDenied
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	if err != nil || len(b) > 65536 {
		return "", ErrUnavailable
	}
	var out struct {
		Token   string `json:"access_token"`
		Type    string `json:"token_type"`
		Issued  string `json:"issued_token_type"`
		Expires int    `json:"expires_in"`
		Scope   string `json:"scope"`
	}
	if json.Unmarshal(b, &out) != nil || out.Token == "" || !strings.EqualFold(out.Type, "Bearer") || out.Issued != accessTokenType || out.Expires <= 0 || out.Expires > 3600 {
		return "", ErrDenied
	}
	if out.Scope != "" && out.Scope != scope {
		return "", ErrDenied
	}
	return out.Token, nil
}
