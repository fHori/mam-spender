package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const userAgent = "mam-spend"

var errRejected = errors.New("MAM did not accept the session token")

type User struct {
	Username   string    `json:"username"`
	Class      string    `json:"class"`
	Points     int       `json:"points"`
	Wedges     int       `json:"wedges"`
	Ratio      string    `json:"ratio"`
	Uploaded   string    `json:"uploaded"`
	Downloaded string    `json:"downloaded"`
	VIPUntil   time.Time `json:"vipUntil"`
}

// Client talks to MAM. MAM can replace mam_id on any reply by sending a new one
// in Set-Cookie. onToken gets it, with good set if the reply was a normal one
// for a live session.
type Client struct {
	base    string
	http    *http.Client
	token   func() string
	onToken func(old, next string, good bool)
}

func newClient(base string, token func() string, onToken func(old, next string, good bool)) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// Purchases are GETs, and Go resends a GET if a reused connection drops.
	// A fresh connection each time rules out buying twice.
	tr.DisableKeepAlives = true
	return &Client{
		base: strings.TrimRight(base, "/"),
		http: &http.Client{
			Timeout:   30 * time.Second,
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		token:   token,
		onToken: onToken,
	}
}

func (c *Client) get(ctx context.Context, path string, query url.Values) (map[string]any, error) {
	token := c.token()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cookie", "mam_id="+token)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	good := false
	defer func() {
		if next := rotatedToken(resp); next != "" && next != token {
			c.onToken(token, next, good)
		}
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}

	switch code := resp.StatusCode; {
	case code == http.StatusUnauthorized, code == http.StatusForbidden, code >= 300 && code < 400:
		return nil, fmt.Errorf("%w (HTTP %d%s)", errRejected, code, reason(body))
	case code == http.StatusTooManyRequests, code == http.StatusServiceUnavailable && resp.Header.Get("Retry-After") != "":
		return nil, waitError{retryAfter(resp.Header.Get("Retry-After"), time.Now())}
	case code == http.StatusNotAcceptable:
		// Other MAM tools treat 406 as a blocked account.
		return nil, waitError{24 * time.Hour}
	case code != http.StatusOK:
		return nil, fmt.Errorf("MAM returned HTTP %d", code)
	}
	var data map[string]any
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil {
		// A dead session gets an HTML page with status 200.
		return nil, fmt.Errorf("%w (no JSON in the reply)", errRejected)
	}
	if path == "/jsonLoad.php" && text(data["uid"]) == "" {
		return nil, fmt.Errorf("%w (no user in the reply)", errRejected)
	}
	good = true
	return data, nil
}

// reason picks the explanation out of an error reply, such as "ASN mismatch".
func reason(body []byte) string {
	var data map[string]any
	if json.Unmarshal(body, &data) != nil {
		return ""
	}
	for _, key := range []string{"msg", "message", "error"} {
		if s := text(data[key]); s != "" {
			return ": " + s[:min(len(s), 200)]
		}
	}
	return ""
}

func rotatedToken(resp *http.Response) string {
	token := ""
	for _, ck := range resp.Cookies() {
		if ck.Name != "mam_id" {
			continue
		}
		expired := ck.MaxAge < 0 || (ck.MaxAge == 0 && !ck.Expires.IsZero() && ck.Expires.Before(time.Now()))
		if !expired && ck.Value != "deleted" && tokenPattern.MatchString(ck.Value) {
			token = ck.Value
		}
	}
	return token
}

func (c *Client) user(ctx context.Context) (User, error) {
	data, err := c.get(ctx, "/jsonLoad.php", nil)
	if err != nil {
		return User{}, err
	}
	points, err := strconv.ParseFloat(text(data["seedbonus"]), 64)
	if err != nil {
		return User{}, errors.New("MAM did not return a points balance")
	}
	u := User{
		Username:   text(data["username"]),
		Class:      text(data["classname"]),
		Points:     int(points),
		Ratio:      text(data["ratio"]),
		Uploaded:   text(data["uploaded"]),
		Downloaded: text(data["downloaded"]),
	}
	u.Wedges, _ = strconv.Atoi(text(data["wedges"]))
	if raw := text(data["vip_until"]); raw != "" && !strings.HasPrefix(raw, "0000") {
		u.VIPUntil, err = time.Parse(time.DateTime, raw)
		if err != nil {
			return User{}, fmt.Errorf("unexpected VIP date %q", raw)
		}
	}
	return u, nil
}

// buy sends one purchase. A nil error means MAM said it succeeded.
func (c *Client) buy(ctx context.Context, query url.Values) error {
	query.Set("_", strconv.FormatInt(time.Now().UnixMilli(), 10))
	data, err := c.get(ctx, "/json/bonusBuy.php/", query)
	if err != nil {
		return err
	}
	if ok, _ := data["success"].(bool); ok {
		return nil
	}
	if msg := text(data["error"]); msg != "" {
		return refusedError(msg)
	}
	return refusedError("no reason given")
}

// refusedError is a clear "no" from MAM, so nothing was bought.
type refusedError string

func (e refusedError) Error() string { return "MAM refused: " + string(e) }

// waitError means MAM asked for fewer requests.
type waitError struct{ d time.Duration }

func (e waitError) Error() string {
	return fmt.Sprintf("MAM is limiting requests, waiting %d h", int((e.d+time.Hour-1)/time.Hour))
}

// retryAfter reads the header as seconds or a date, and waits an hour at least.
func retryAfter(v string, now time.Time) time.Duration {
	d := time.Duration(0)
	if n, err := strconv.Atoi(v); err == nil {
		d = time.Duration(min(n, 7*86400)) * time.Second
	} else if t, err := http.ParseTime(v); err == nil {
		d = t.Sub(now)
	}
	return min(max(d, time.Hour), 7*24*time.Hour)
}

func text(v any) string {
	switch v := v.(type) {
	case string:
		return strings.TrimSpace(v)
	case json.Number:
		return v.String()
	}
	return ""
}

var (
	tokenPattern  = regexp.MustCompile(`^[A-Za-z0-9%._~+/=-]{12,1000}$`)
	tokenInHeader = regexp.MustCompile(`(?:^|[;\s])mam_id=([^;\s]+)`)
)

// parseToken accepts a bare token or a string containing mam_id=...
func parseToken(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if m := tokenInHeader.FindStringSubmatch(raw); m != nil {
		raw = m[1]
	}
	if !tokenPattern.MatchString(raw) {
		return "", errors.New("that does not look like a mam_id token")
	}
	return raw, nil
}
