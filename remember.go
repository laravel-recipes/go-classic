package classic

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"go.laravel.com/web"
)

// RememberCookie translates the remember-me cookie between Laravel Classic's
// format, "id|remember_token|signature" in the remember_web_<sha1> cookie,
// and Laravel for Go's JSON remember_web cookie, so a user remembered by
// either app stays logged in on both. Append it to the web middleware group
// right before auth.Session.
type RememberCookie struct{}

type goRemembered struct {
	ID          string `json:"id"`
	Token       string `json:"token"`
	Fingerprint string `json:"fingerprint"`
}

// Handle shows auth.Session Laravel Classic's cookie as its own, and turns
// the cookie auth.Session sets or forgets back into Laravel Classic's.
func (RememberCookie) Handle(r *web.Request, next web.Next) *web.Response {
	if translated, err := rememberedToGo(r); err != nil {
		return web.Fail(err)
	} else if translated != nil {
		r.SetCookies(append(withoutCookie(r.Cookies(), goRememberCookie), translated))
	}

	res := next(r)

	for i, c := range res.Cookies() {
		if c.Name != goRememberCookie {
			continue
		}
		classic := *c
		classic.Name = rememberCookie
		if c.MaxAge >= 0 && c.Value != "" {
			value, err := rememberedToClassic(r.Context(), c.Value)
			if err != nil {
				return web.Fail(err)
			}
			classic.Value = value
		}
		res.Cookies()[i] = &classic
	}
	return res
}

func rememberedToGo(r *web.Request) (*http.Cookie, error) {
	sent, err := r.Cookie(rememberCookie)
	if err != nil {
		return nil, nil
	}
	// Recaller::valid(): "id|token|hash", with an id and a token.
	segments := strings.SplitN(sent.Value, "|", 3)
	if len(segments) < 3 || strings.TrimSpace(segments[0]) == "" || strings.TrimSpace(segments[1]) == "" {
		return nil, nil
	}

	password, err := passwordOf(r.Context(), segments[0])
	if err != nil || password == "" {
		return nil, err
	}
	sigs, err := signaturesFrom(r.Context())
	if err != nil {
		return nil, err
	}
	fingerprint := sigs.toGo(password, segments[2])
	if fingerprint == "" {
		return nil, nil
	}

	value, err := json.Marshal(goRemembered{ID: segments[0], Token: segments[1], Fingerprint: fingerprint})
	if err != nil {
		return nil, err
	}
	return &http.Cookie{Name: goRememberCookie, Value: string(value)}, nil
}

func rememberedToClassic(ctx context.Context, value string) (string, error) {
	var remembered goRemembered
	if err := json.Unmarshal([]byte(value), &remembered); err != nil {
		return "", err
	}
	password, err := passwordOf(ctx, remembered.ID)
	if err != nil || password == "" {
		return "", err
	}
	sigs, err := signaturesFrom(ctx)
	if err != nil {
		return "", err
	}
	return remembered.ID + "|" + remembered.Token + "|" + sigs.toClassic(password, remembered.Fingerprint), nil
}

func withoutCookie(cookies []*http.Cookie, name string) []*http.Cookie {
	kept := make([]*http.Cookie, 0, len(cookies))
	for _, c := range cookies {
		if c.Name != name {
			kept = append(kept, c)
		}
	}
	return kept
}
