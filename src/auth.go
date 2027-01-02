package src

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

const (
	clientID    = "https://chatgpt.com/oauth/client.json"
	redirectURI = "https://chatgpt.com/connector_platform_oauth_redirect"
	scope       = "bridge"
)

type credential struct {
	Digest string
	Until  time.Time
}

type authorization struct {
	Pair, Code, Access, Refresh credential
	Challenge                   string
	UsedRefresh                 map[string]time.Time `json:",omitempty"`
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (c *credential) issue(ttl time.Duration) string {
	value := rand.Text()
	*c = credential{digest(value), time.Now().UTC().Add(ttl)}
	return value
}

func (c credential) matches(value string) bool {
	return time.Now().Before(c.Until) && subtle.ConstantTimeCompare([]byte(c.Digest), []byte(digest(value))) == 1
}

func pair() error {
	var code string
	err := transaction(func(s *state) error {
		code = s.Auth.Pair.issue(10 * time.Minute)
		return nil
	})
	if err == nil {
		fmt.Println(code)
	}
	return err
}

func (s *state) revoke() {
	s.Auth = authorization{}
	for _, e := range s.Events {
		e.Revoked = true
		e.Interaction = nil
	}
	for _, m := range s.Replies {
		if m.Discord != nil && m.Discord.Status == "pending" {
			m.Discord.Status = "revoked"
		}
	}
	for id := range s.Subscriptions {
		s.stop(id, "revoked")
	}
}

func sendJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

type server struct {
	origin string
	bot    *discordBot
}

func (b server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		sendJSON(w, 200, object{
			"issuer":                                         b.origin,
			"authorization_endpoint":                         b.origin + "/authorize",
			"token_endpoint":                                 b.origin + "/token",
			"revocation_endpoint":                            b.origin + "/revoke",
			"response_types_supported":                       []string{"code"},
			"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":               []string{"S256"},
			"token_endpoint_auth_methods_supported":          []string{"none"},
			"authorization_response_iss_parameter_supported": true,
			"client_id_metadata_document_supported":          true,
			"scopes_supported":                               []string{scope},
		})
	})
	resource := func(w http.ResponseWriter, r *http.Request) {
		sendJSON(w, 200, object{
			"resource":                 b.origin + "/mcp",
			"authorization_servers":    []string{b.origin},
			"scopes_supported":         []string{scope},
			"bearer_methods_supported": []string{"header"},
		})
	}
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", resource)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", resource)
	mux.HandleFunc("GET /authorize", b.authorize)
	mux.HandleFunc("POST /authorize", b.authorize)
	mux.HandleFunc("POST /token", b.token)
	mux.HandleFunc("POST /revoke", b.token)
	mux.HandleFunc("/mcp", b.mcp)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		origin := r.Header.Get("Origin")
		fromChatGPT := r.URL.Path == "/mcp" && origin == "https://chatgpt.com"
		if origins := r.Header.Values("Origin"); len(origins) > 1 || (len(origins) == 1 && origin != b.origin && !fromChatGPT) {
			w.WriteHeader(403)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

var pkceVerifier = regexp.MustCompile(`^[a-zA-Z0-9._~-]{43,128}$`)
var pairAttempts = rate.NewLimiter(1, 5)

func (b server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	challenge := q.Get("code_challenge")
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(challenge)
	if q.Get("client_id") != clientID || q.Get("redirect_uri") != redirectURI ||
		q.Get("resource") != b.origin+"/mcp" || q.Get("response_type") != "code" ||
		q.Get("code_challenge_method") != "S256" || err != nil || len(decoded) != 32 ||
		q.Get("state") == "" || (q.Get("scope") != "" && q.Get("scope") != scope) {
		http.Error(w, "Invalid ChatGPT authorization request.", 400)
		return
	}
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><title>Link DiscordDotBridge</title>
<h1>Link ChatGPT to DiscordDotBridge</h1>
<p>ChatGPT can receive messages and record replies. With Discord enabled it can also read attachments,
send DMs to the application owner, reply to <code>/dot</code> publicly by default and change the bot's name and avatar.</p>
<p>This replaces the previous connection and its subscriptions.
Only continue if you just started this connection in ChatGPT.</p>
<form method="post">
<label>Run <code>./discorddotbridge pair</code> on your server and paste the code here.
<input name="pair" type="password" autocomplete="off" required></label>
<button>Allow access</button>
</form>`)
		return
	}
	if r.Header.Get("Origin") != b.origin || r.ParseForm() != nil {
		w.WriteHeader(403)
		return
	}

	// The CLI may have issued a new pairing code since the last state read.
	pair := strings.TrimSpace(r.PostForm.Get("pair"))
	if !lastAuth.Load().Pair.matches(pair) && !pairAttempts.Allow() {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}

	var code string
	err = transaction(func(s *state) error {
		if !s.Auth.Pair.matches(pair) {
			return nil
		}
		s.Auth.Pair = credential{}
		s.Auth.Challenge = challenge
		code = s.Auth.Code.issue(time.Minute)
		return nil
	})
	if err != nil {
		w.WriteHeader(500)
		return
	}
	if code == "" {
		http.Error(w, "Invalid or expired code. Run ./discorddotbridge pair and try again.", 403)
		return
	}
	params := url.Values{"iss": {b.origin}, "state": {q.Get("state")}, "code": {code}}
	http.Redirect(w, r, redirectURI+"?"+params.Encode(), http.StatusSeeOther)
}

var invalidGrant = errors.New("invalid OAuth grant")

func (a *authorization) canRevoke(token string) bool {
	return a.Refresh.matches(token) || a.Access.matches(token)
}

func (a *authorization) knownGrant(form url.Values) bool {
	switch form.Get("grant_type") {
	case "authorization_code":
		return a.Code.matches(form.Get("code"))
	case "refresh_token":
		token := form.Get("refresh_token")
		return a.Refresh.matches(token) || time.Now().Before(a.UsedRefresh[digest(token)])
	}
	return false
}

func (b server) token(w http.ResponseWriter, r *http.Request) {
	if r.ParseForm() != nil {
		sendJSON(w, 400, object{"error": "invalid_request"})
		return
	}
	form := r.PostForm
	current := lastAuth.Load()
	if r.URL.Path == "/revoke" {
		if !current.canRevoke(form.Get("token")) {
			w.WriteHeader(200)
			return
		}
	} else if !current.knownGrant(form) {
		sendJSON(w, 400, object{"error": "invalid_grant"})
		return
	}

	var access, refresh string
	var replay bool
	err := transaction(func(s *state) error {
		auth := &s.Auth
		if r.URL.Path == "/revoke" {
			if auth.canRevoke(form.Get("token")) {
				s.revoke()
			}
			return nil
		}
		if form.Get("client_id") != clientID || (form.Has("scope") && form.Get("scope") != scope) {
			return invalidGrant
		}
		resource := form.Get("resource")
		switch form.Get("grant_type") {
		case "authorization_code":
			verifier := form.Get("code_verifier")
			if resource != b.origin+"/mcp" || form.Get("redirect_uri") != redirectURI ||
				!auth.Code.matches(form.Get("code")) || !pkceVerifier.MatchString(verifier) ||
				digest(verifier) != auth.Challenge {
				return invalidGrant
			}
			// Only a successful code exchange replaces the previous connection.
			s.revoke()
			s.Origin = b.origin
		case "refresh_token":
			if resource != "" && resource != b.origin+"/mcp" {
				return invalidGrant
			}
			token := form.Get("refresh_token")
			now := time.Now()
			if !auth.Refresh.matches(token) {
				if now.Before(auth.UsedRefresh[digest(token)]) {
					s.revoke()
					replay = true
					return nil // Commit the revocation before returning invalid_grant.
				}
				return invalidGrant
			}

			if auth.UsedRefresh == nil {
				auth.UsedRefresh = make(map[string]time.Time)
			}
			maps.DeleteFunc(auth.UsedRefresh, func(_ string, until time.Time) bool {
				return !now.Before(until)
			})
			auth.UsedRefresh[auth.Refresh.Digest] = auth.Refresh.Until
		default:
			return invalidGrant
		}
		access = auth.Access.issue(time.Hour)
		refresh = auth.Refresh.issue(30 * 24 * time.Hour)
		return nil
	})
	if errors.Is(err, invalidGrant) || (err == nil && replay) {
		sendJSON(w, 400, object{"error": "invalid_grant"})
	} else if err != nil {
		w.WriteHeader(500)
	} else if r.URL.Path == "/revoke" {
		w.WriteHeader(200)
	} else {
		sendJSON(w, 200, object{
			"access_token":  access,
			"refresh_token": refresh,
			"expires_in":    3600,
			"token_type":    "Bearer",
			"scope":         scope,
		})
	}
}
