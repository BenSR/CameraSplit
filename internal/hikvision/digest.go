package hikvision

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"net/http"
	"strings"
	"sync"
)

// DigestClient performs HTTP requests with automatic RFC 2617/7616 Digest Auth
// (MD5 / SHA-256, qop=auth) and Basic Auth fallback, as used by Hikvision ISAPI.
type DigestClient struct {
	HTTPClient *http.Client
	Username   string
	Password   string

	mu        sync.Mutex
	challenge *digestChallenge
	nc        uint32
}

type digestChallenge struct {
	Realm     string
	Nonce     string
	Opaque    string
	Qop       string
	Algorithm string
}

// NewDigestClient constructs an authenticated HTTP client for a Hikvision DVR.
func NewDigestClient(httpClient *http.Client, username, password string) *DigestClient {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &DigestClient{
		HTTPClient: httpClient,
		Username:   username,
		Password:   password,
	}
}

// Do executes req with Digest (or Basic) authentication, automatically retrying once on 401.
func (d *DigestClient) Do(req *http.Request) (*http.Response, error) {
	// Attempt preemptive digest auth if we already have a cached challenge.
	d.mu.Lock()
	cached := d.challenge
	d.mu.Unlock()

	if cached != nil && d.Username != "" {
		reqClone := req.Clone(req.Context())
		if authHdr, err := d.buildDigestHeader(cached, reqClone.Method, reqClone.URL.RequestURI()); err == nil {
			reqClone.Header.Set("Authorization", authHdr)
			resp, err := d.HTTPClient.Do(reqClone)
			if err != nil {
				return nil, err
			}
			if resp.StatusCode != http.StatusUnauthorized {
				return resp, nil
			}
			// Challenge stale or expired; fall through to parse the fresh WWW-Authenticate header.
			wwwAuth := resp.Header.Values("WWW-Authenticate")
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			return d.retryWithChallenges(req, wwwAuth)
		}
	}

	// Initial unauthenticated request to obtain the 401 challenge.
	firstReq := req.Clone(req.Context())
	resp, err := d.HTTPClient.Do(firstReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized || d.Username == "" {
		return resp, nil
	}
	wwwAuth := resp.Header.Values("WWW-Authenticate")
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	return d.retryWithChallenges(req, wwwAuth)
}

func (d *DigestClient) retryWithChallenges(req *http.Request, headers []string) (*http.Response, error) {
	var digestHdr, basicHdr string
	for _, h := range headers {
		low := strings.ToLower(strings.TrimSpace(h))
		if strings.HasPrefix(low, "digest ") && digestHdr == "" {
			digestHdr = h
		} else if strings.HasPrefix(low, "basic") && basicHdr == "" {
			basicHdr = h
		}
	}

	authReq := req.Clone(req.Context())
	if digestHdr != "" {
		ch := parseDigestChallenge(digestHdr)
		d.mu.Lock()
		d.challenge = ch
		d.nc = 0
		d.mu.Unlock()

		hdr, err := d.buildDigestHeader(ch, authReq.Method, authReq.URL.RequestURI())
		if err != nil {
			return nil, err
		}
		authReq.Header.Set("Authorization", hdr)
		return d.HTTPClient.Do(authReq)
	}

	if basicHdr != "" {
		token := base64.StdEncoding.EncodeToString([]byte(d.Username + ":" + d.Password))
		authReq.Header.Set("Authorization", "Basic "+token)
		return d.HTTPClient.Do(authReq)
	}

	return nil, fmt.Errorf("server returned 401 without supported WWW-Authenticate challenge")
}

func (d *DigestClient) buildDigestHeader(ch *digestChallenge, method, uri string) (string, error) {
	if uri == "" {
		uri = "/"
	}
	alg := strings.ToUpper(strings.TrimSpace(ch.Algorithm))
	if alg == "" {
		alg = "MD5"
	}

	hashFn := func(s string) string {
		var h hash.Hash
		switch alg {
		case "SHA-256", "SHA-256-SESS":
			h = sha256.New()
		default:
			h = md5.New()
		}
		_, _ = h.Write([]byte(s))
		return hex.EncodeToString(h.Sum(nil))
	}

	ha1 := hashFn(fmt.Sprintf("%s:%s:%s", d.Username, ch.Realm, d.Password))
	ha2 := hashFn(fmt.Sprintf("%s:%s", method, uri))

	// Determine qop
	qop := ""
	for _, opt := range strings.Split(ch.Qop, ",") {
		if strings.TrimSpace(strings.ToLower(opt)) == "auth" {
			qop = "auth"
			break
		}
	}

	var response string
	var cnonce string
	var ncStr string
	if qop != "" {
		d.mu.Lock()
		d.nc++
		ncStr = fmt.Sprintf("%08x", d.nc)
		d.mu.Unlock()

		cnonceBytes := make([]byte, 8)
		_, _ = rand.Read(cnonceBytes)
		cnonce = hex.EncodeToString(cnonceBytes)

		if strings.HasSuffix(alg, "-SESS") {
			ha1 = hashFn(fmt.Sprintf("%s:%s:%s", ha1, ch.Nonce, cnonce))
		}
		response = hashFn(fmt.Sprintf("%s:%s:%s:%s:%s:%s", ha1, ch.Nonce, ncStr, cnonce, qop, ha2))
	} else {
		response = hashFn(fmt.Sprintf("%s:%s:%s", ha1, ch.Nonce, ha2))
	}

	parts := []string{
		fmt.Sprintf(`username="%s"`, escapeQuoted(d.Username)),
		fmt.Sprintf(`realm="%s"`, escapeQuoted(ch.Realm)),
		fmt.Sprintf(`nonce="%s"`, escapeQuoted(ch.Nonce)),
		fmt.Sprintf(`uri="%s"`, escapeQuoted(uri)),
		fmt.Sprintf(`response="%s"`, response),
	}
	if ch.Algorithm != "" {
		parts = append(parts, fmt.Sprintf(`algorithm=%s`, ch.Algorithm))
	}
	if qop != "" {
		parts = append(parts, fmt.Sprintf(`qop=%s`, qop))
		parts = append(parts, fmt.Sprintf(`nc=%s`, ncStr))
		parts = append(parts, fmt.Sprintf(`cnonce="%s"`, cnonce))
	}
	if ch.Opaque != "" {
		parts = append(parts, fmt.Sprintf(`opaque="%s"`, escapeQuoted(ch.Opaque)))
	}
	return "Digest " + strings.Join(parts, ", "), nil
}

func escapeQuoted(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

func parseDigestChallenge(header string) *digestChallenge {
	s := strings.TrimSpace(header)
	if len(s) >= 7 && strings.EqualFold(s[:7], "digest ") {
		s = s[7:]
	}
	ch := &digestChallenge{}
	for len(s) > 0 {
		s = strings.TrimLeft(s, " \t,")
		if s == "" {
			break
		}
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(s[:eq]))
		s = strings.TrimSpace(s[eq+1:])
		var val string
		if len(s) > 0 && s[0] == '"' {
			s = s[1:]
			var sb strings.Builder
			for len(s) > 0 {
				if s[0] == '\\' && len(s) > 1 {
					sb.WriteByte(s[1])
					s = s[2:]
					continue
				}
				if s[0] == '"' {
					s = s[1:]
					break
				}
				sb.WriteByte(s[0])
				s = s[1:]
			}
			val = sb.String()
		} else {
			comma := strings.IndexByte(s, ',')
			if comma < 0 {
				val = strings.TrimSpace(s)
				s = ""
			} else {
				val = strings.TrimSpace(s[:comma])
				s = s[comma+1:]
			}
		}

		switch key {
		case "realm":
			ch.Realm = val
		case "nonce":
			ch.Nonce = val
		case "opaque":
			ch.Opaque = val
		case "qop":
			ch.Qop = val
		case "algorithm":
			ch.Algorithm = val
		}
	}
	return ch
}
