package alert

import (
	"encoding/json"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/xiaoyannzbbb/procmesh/internal/control"
)

// deliveryError exposes only the safe message to logging and persistence. The
// original error remains available to errors.Is/As for classification; callers
// must not serialize an unwrapped cause, which can contain transport credentials.
type deliveryError struct {
	text  string
	cause error
}

func (e *deliveryError) Error() string { return e.text }
func (e *deliveryError) Unwrap() error { return e.cause }

// SanitizeDeliveryError makes an external-delivery failure safe for logs,
// storage and responses while preserving its original errors.Is/As semantics.
// In addition to URL credentials it hides configured secrets and header values
// even when a transport or provider echoes them outside the request URL.
func SanitizeDeliveryError(ch control.AlertChannel, err error) error {
	if err == nil {
		return nil
	}
	text := SanitizeDeliveryErrorText(err.Error())
	secrets := deliveryConfigSecrets(ch.ConfigJSON)
	if len(secrets) > 0 {
		pairs := make([]string, 0, len(secrets)*2)
		for _, secret := range secrets {
			pairs = append(pairs, secret, "[redacted]")
		}
		text = strings.NewReplacer(pairs...).Replace(text)
	}
	return &deliveryError{text: text, cause: err}
}

var deliveryURLPattern = regexp.MustCompile("(?i)\\b[a-z][a-z0-9+.-]*://[^\\s<>\"]+")
var deliveryQuotedURLPattern = regexp.MustCompile(`(?i)"[a-z][a-z0-9+.-]*://(?:\\.|[^"\\])*"`)

// These labels also protect older errors containing credentials echoed outside
// URLs, where the channel configuration may no longer be available.
var deliveryCredentialPattern = regexp.MustCompile(`(?i)(\b(?:access[_-]?token|token|sign|signature|secret|hmac[_-]?secret|password|passwd|api[_-]?key|x-procmesh-signature)\b["']?\s*[:=]\s*)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;]+)`)
var deliveryAuthorizationPattern = regexp.MustCompile(`(?i)(\b(?:authorization|proxy-authorization)\b["']?\s*[:=]\s*)[^\r\n,;]+`)

// SanitizeDeliveryErrorText protects historical delivery errors at read
// boundaries without requiring the original channel configuration. URLs retain
// only scheme and host: webhook credentials can live in any path segment, not
// just in a query string. Provider/error-class text surrounding URLs is retained.
func SanitizeDeliveryErrorText(text string) string {
	// url.Error and URL parse failures quote their URLs. Match the complete
	// quoted form first, including spaces or escaped control characters in an
	// invalid URL, rather than exposing the part after the first whitespace.
	text = deliveryQuotedURLPattern.ReplaceAllStringFunc(text, func(quoted string) string {
		raw, err := strconv.Unquote(quoted)
		if err != nil {
			return `"[redacted URL]"`
		}
		return strconv.Quote(safeDeliveryURL(raw))
	})
	text = deliveryURLPattern.ReplaceAllStringFunc(text, safeDeliveryURL)
	text = deliveryAuthorizationPattern.ReplaceAllString(text, "${1}[redacted]")
	return deliveryCredentialPattern.ReplaceAllString(text, "${1}[redacted]")
}

func safeDeliveryURL(raw string) string {
	// Parse just the authority, so an invalid escape in a secret-bearing path
	// cannot stop redaction or hide the otherwise useful destination hostname.
	schemeEnd := strings.Index(raw, "://") + 3
	if schemeEnd < 3 {
		return "[redacted URL]"
	}
	authorityEnd := len(raw)
	if i := strings.IndexAny(raw[schemeEnd:], "/?#"); i >= 0 {
		authorityEnd = schemeEnd + i
	}
	u, err := url.Parse(raw[:authorityEnd])
	if err != nil || u.Host == "" || u.Opaque != "" {
		return "[redacted URL]"
	}
	u.User = nil
	if authorityEnd < len(raw) {
		return u.String() + "/[redacted]"
	}
	return u.String()
}

func deliveryConfigSecrets(raw string) []string {
	var cfg map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &cfg) != nil {
		return nil
	}
	values := make(map[string]struct{})
	add := func(value string) {
		if value == "" {
			return
		}
		values[value] = struct{}{}
		values[url.QueryEscape(value)] = struct{}{}
		values[url.PathEscape(value)] = struct{}{}
		if encoded, err := json.Marshal(value); err == nil {
			values[string(encoded[1:len(encoded)-1])] = struct{}{}
		}
	}
	for key, encoded := range cfg {
		switch strings.ToLower(key) {
		case "secret", "hmac_secret", "password", "username":
			var value string
			if json.Unmarshal(encoded, &value) == nil {
				add(value)
			}
		case "headers":
			var headers map[string]string
			if json.Unmarshal(encoded, &headers) == nil {
				for _, value := range headers {
					add(value)
					// Bearer/Basic authentication may be echoed without its scheme.
					if i := strings.IndexAny(value, " \t"); i >= 0 {
						add(strings.TrimSpace(value[i+1:]))
					}
				}
			}
		case "url", "webhook_url":
			var rawURL string
			if json.Unmarshal(encoded, &rawURL) != nil {
				continue
			}
			u, err := url.Parse(rawURL)
			if err != nil {
				continue
			}
			if u.User != nil {
				add(u.User.Username())
				password, _ := u.User.Password()
				add(password)
			}
			for _, parts := range [][]string{strings.Split(u.Path, "/"), strings.Split(u.EscapedPath(), "/")} {
				for _, part := range parts {
					add(part)
				}
			}
			for _, vals := range u.Query() {
				for _, value := range vals {
					add(value)
				}
			}
			add(u.Fragment)
		}
	}
	secrets := make([]string, 0, len(values))
	for value := range values {
		secrets = append(secrets, value)
	}
	// Replace longer credentials before their substrings, in one pass, so a
	// redaction marker is never interpreted as another configured secret.
	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i]) == len(secrets[j]) {
			return secrets[i] < secrets[j]
		}
		return len(secrets[i]) > len(secrets[j])
	})
	return secrets
}
