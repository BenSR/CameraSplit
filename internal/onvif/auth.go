package onvif

import (
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/xml"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/BenSR/CameraSplit/internal/config"
)

// AuthConfig configures ONVIF SOAP request authentication.
type AuthConfig struct {
	Mode             string
	Username         string
	Password         string
	ClockSkewSeconds int
}

// UsernameToken holds parsed WS-Security UsernameToken fields from a SOAP Header.
type UsernameToken struct {
	Username     string
	Password     string
	PasswordType string
	Nonce        string
	Created      string
}

// IsPublicAction returns true for ONVIF operations allowed without credentials per ONVIF Core Spec.
func IsPublicAction(action string) bool {
	switch action {
	case "GetSystemDateAndTime", "GetCapabilities", "GetServices", "GetServiceCapabilities", "GetWsdlUrl":
		return true
	default:
		return false
	}
}

// Authorize validates an incoming ONVIF HTTP/SOAP request against AuthConfig.
func Authorize(r *http.Request, token *UsernameToken, cfg AuthConfig) bool {
	switch cfg.Mode {
	case config.AuthModeNone, config.AuthModePassthrough:
		return true
	}

	// If no password/username is configured at all, allow access.
	if cfg.Username == "" && cfg.Password == "" {
		return true
	}

	// 1. Check WS-Security UsernameToken in SOAP header.
	if token != nil && token.Username != "" {
		if subtle.ConstantTimeCompare([]byte(token.Username), []byte(cfg.Username)) != 1 {
			return false
		}
		isDigest := strings.Contains(strings.ToLower(token.PasswordType), "passworddigest") || token.Nonce != ""
		if isDigest {
			return verifyWSSEDigest(token, cfg.Password, cfg.ClockSkewSeconds)
		}
		return subtle.ConstantTimeCompare([]byte(token.Password), []byte(cfg.Password)) == 1
	}

	// 2. Fallback to HTTP Basic authentication if provided.
	if user, pass, ok := r.BasicAuth(); ok {
		return subtle.ConstantTimeCompare([]byte(user), []byte(cfg.Username)) == 1 &&
			subtle.ConstantTimeCompare([]byte(pass), []byte(cfg.Password)) == 1
	}

	return false
}

func verifyWSSEDigest(tok *UsernameToken, password string, clockSkewSec int) bool {
	if tok.Nonce == "" || tok.Created == "" || tok.Password == "" {
		return false
	}
	if clockSkewSec > 0 {
		created, err := parseWSSETime(tok.Created)
		if err != nil {
			return false
		}
		if math.Abs(time.Since(created).Seconds()) > float64(clockSkewSec) {
			return false
		}
	}

	nonceBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(tok.Nonce))
	if err != nil {
		return false
	}
	h := sha1.New()
	_, _ = h.Write(nonceBytes)
	_, _ = h.Write([]byte(strings.TrimSpace(tok.Created)))
	_, _ = h.Write([]byte(password))
	expected := base64.StdEncoding.EncodeToString(h.Sum(nil))

	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(tok.Password)), []byte(expected)) == 1
}

func parseWSSETime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05Z",
		"2006-01-02T15:04:05.000Z",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, &xml.SyntaxError{Msg: "invalid WSSE timestamp"}
}

// ComputeWSSEDigest is a helper for tests and diagnostics to compute a valid ONVIF PasswordDigest.
func ComputeWSSEDigest(nonceRaw []byte, created, password string) (nonceB64, digestB64 string) {
	nonceB64 = base64.StdEncoding.EncodeToString(nonceRaw)
	h := sha1.New()
	_, _ = h.Write(nonceRaw)
	_, _ = h.Write([]byte(created))
	_, _ = h.Write([]byte(password))
	digestB64 = base64.StdEncoding.EncodeToString(h.Sum(nil))
	return nonceB64, digestB64
}

// ParsedSOAP holds extracted fields from any SOAP 1.1 or 1.2 ONVIF request regardless of namespace prefixes.
type ParsedSOAP struct {
	Action             string
	MessageID          string
	Token              *UsernameToken
	ProfileToken       string
	ConfigurationToken string
	Category           string
	IncludeCapability  bool
	Timeout            string
	MessageLimit       int
	TerminationTime    string
}

// ParseSOAPRequest decodes a SOAP 1.1/1.2 XML envelope tolerating arbitrary namespace prefixes.
func ParseSOAPRequest(r io.Reader) (*ParsedSOAP, error) {
	dec := xml.NewDecoder(r)
	parsed := &ParsedSOAP{}

	var stack []string
	var inHeader, inBody, inUsernameToken bool
	var tok UsernameToken

	for {
		t, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}

		switch elem := t.(type) {
		case xml.StartElement:
			name := elem.Name.Local
			stack = append(stack, name)

			switch name {
			case "Header":
				if len(stack) == 2 {
					inHeader = true
				}
			case "Body":
				if len(stack) == 2 {
					inBody = true
				}
			case "UsernameToken":
				if inHeader {
					inUsernameToken = true
				}
			case "Password":
				if inUsernameToken {
					for _, attr := range elem.Attr {
						if attr.Name.Local == "Type" {
							tok.PasswordType = attr.Value
						}
					}
				}
			}

			// First child inside <Body> is the ONVIF operation name.
			if inBody && len(stack) == 3 && parsed.Action == "" {
				parsed.Action = name
			}

		case xml.CharData:
			if len(stack) == 0 {
				continue
			}
			val := strings.TrimSpace(string(elem))
			if val == "" {
				continue
			}
			cur := stack[len(stack)-1]
			if inHeader {
				if inUsernameToken {
					switch cur {
					case "Username":
						tok.Username = val
					case "Password":
						tok.Password = val
					case "Nonce":
						tok.Nonce = val
					case "Created":
						tok.Created = val
					}
				} else if cur == "MessageID" {
					parsed.MessageID = val
				}
			}
			if inBody {
				switch cur {
				case "ProfileToken":
					parsed.ProfileToken = val
				case "ConfigurationToken":
					parsed.ConfigurationToken = val
				case "Category":
					parsed.Category = val
				case "IncludeCapability":
					parsed.IncludeCapability = strings.EqualFold(val, "true") || val == "1"
				case "Timeout":
					parsed.Timeout = val
				case "MessageLimit":
					n := 0
					for _, c := range val {
						if c >= '0' && c <= '9' {
							n = n*10 + int(c-'0')
						}
					}
					parsed.MessageLimit = n
				case "TerminationTime", "InitialTerminationTime":
					parsed.TerminationTime = val
				}
			}

		case xml.EndElement:
			name := elem.Name.Local
			if name == "Header" && len(stack) == 2 {
				inHeader = false
			}
			if name == "Body" && len(stack) == 2 {
				inBody = false
			}
			if name == "UsernameToken" {
				inUsernameToken = false
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}

	if tok.Username != "" || tok.Password != "" {
		parsed.Token = &tok
	}
	return parsed, nil
}
