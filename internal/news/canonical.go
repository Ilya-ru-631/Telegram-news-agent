package news

import (
	"net"
	"net/url"
	"strings"
)

// redirectParams — параметры, в которых редиректоры кладут целевую ссылку.
var redirectParams = []string{
	"url", "u", "q", "to", "target",
	"redirect", "redirect_url", "redirect_uri", "dest", "destination",
}

// CanonicalLink приводит ссылку к каноническому виду для дедупликации и
// показа: убирает фрагмент, www, стандартные порты, utm-метки и другие
// трекеры, сортирует параметры и разворачивает простые редиректы.
func CanonicalLink(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	for depth := 0; depth < 3; depth++ {
		next := unwrapRedirect(raw)
		if next == "" || next == raw {
			break
		}
		raw = next
	}

	u, err := url.Parse(raw)
	if err != nil || (u.Scheme == "" && u.Host == "") {
		return raw
	}

	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme == "http" || u.Scheme == "https" {
		host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
		host = strings.TrimPrefix(host, "www.")
		port := u.Port()
		if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
			port = ""
		}
		switch {
		case port != "":
			u.Host = net.JoinHostPort(host, port)
		case strings.Contains(host, ":"):
			u.Host = "[" + host + "]"
		default:
			u.Host = host
		}
	} else {
		u.Host = strings.ToLower(u.Host)
	}

	u.Fragment = ""
	u.RawFragment = ""
	if u.RawQuery != "" {
		q := u.Query()
		for key := range q {
			if isTrackingParam(strings.ToLower(key)) {
				q.Del(key)
			}
		}
		u.RawQuery = q.Encode()
	}
	if len(u.Path) > 1 {
		u.Path = strings.TrimRight(u.Path, "/")
	}
	u.RawPath = ""
	return u.String()
}

// unwrapRedirect возвращает целевую ссылку, если raw — простой редирект
// вида /redirect?url=https://..., l.php?u=... или google.com/url?q=...
func unwrapRedirect(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	q := u.Query()
	for _, want := range redirectParams {
		for key, values := range q {
			if strings.ToLower(key) != want || len(values) == 0 {
				continue
			}
			val := strings.TrimSpace(values[0])
			if strings.HasPrefix(val, "http://") || strings.HasPrefix(val, "https://") {
				return val
			}
		}
	}
	return ""
}

func isTrackingParam(key string) bool {
	if strings.HasPrefix(key, "utm_") {
		return true
	}
	switch key {
	case "fbclid", "gclid", "yclid", "msclkid", "dclid", "gbraid", "wbraid", "twclid",
		"mc_cid", "mc_eid", "_openstat", "igshid", "ref_src", "spm":
		return true
	}
	return false
}
