package writer

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"newsbot/internal/news"
)

var (
	urlPattern = regexp.MustCompile("https?://[^\\s<>\"'`]+")

	mdImagePattern     = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	mdLinkPattern      = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	mdFencePattern     = regexp.MustCompile("(?m)^[ \t]*```[a-zA-Z0-9_+.-]*[ \t]*\n?")
	mdInlineCode       = regexp.MustCompile("`([^`\n]+)`")
	mdHeadingPattern   = regexp.MustCompile(`(?m)^[ \t]{0,3}#{1,6}[ \t]+`)
	mdQuotePattern     = regexp.MustCompile(`(?m)^[ \t]{0,3}>[ \t]?`)
	mdHRPattern        = regexp.MustCompile(`(?m)^[ \t]{0,3}(-{3,}|\*{3,}|_{3,})[ \t]*$`)
	mdBoldStarPattern  = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	mdBoldUnderPattern = regexp.MustCompile(`\b__([^_\n]+)__\b`)
	mdItalicStar       = regexp.MustCompile(`\*([^*\n]+)\*`)

	mdLeftovers = []*regexp.Regexp{
		regexp.MustCompile(`\*\*`),
		regexp.MustCompile("```"),
		regexp.MustCompile("`[^`\n]+`"),
		regexp.MustCompile(`(?m)^[ \t]{0,3}#{1,6}[ \t]+`),
		regexp.MustCompile(`!?\[[^\]]+\]\([^)]+\)`),
		regexp.MustCompile(`\b__[^_\n]+__\b`),
	}
)

// cleanPost приводит ответ LLM к требованиям канала: убирает Markdown,
// оставляет только ссылки из материалов и ограничивает длину поста.
func cleanPost(raw string, items []news.Item) string {
	allowed := allowedLinks(items)

	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")

	s = mdImagePattern.ReplaceAllString(s, "")
	s = mdLinkPattern.ReplaceAllStringFunc(s, func(m string) string {
		parts := mdLinkPattern.FindStringSubmatch(m)
		text := strings.TrimSpace(parts[1])
		link := strings.TrimSpace(parts[2])
		if !allowed[linkKey(link)] {
			return text
		}
		if text == "" || text == link {
			return link
		}
		return text + " (" + link + ")"
	})
	s = mdFencePattern.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "```", "")
	s = mdInlineCode.ReplaceAllString(s, "$1")
	s = mdHeadingPattern.ReplaceAllString(s, "")
	s = mdQuotePattern.ReplaceAllString(s, "")
	s = mdHRPattern.ReplaceAllString(s, "")
	s = mdBoldStarPattern.ReplaceAllString(s, "$1")
	s = mdBoldUnderPattern.ReplaceAllString(s, "$1")
	s = mdItalicStar.ReplaceAllString(s, "$1")

	s = filterLinks(s, allowed)
	s = tidyText(s)
	s = truncatePost(s)
	s = filterLinks(s, allowed)
	return tidyText(s)
}

// validatePost проверяет итоговый пост: непустой, в пределах лимита,
// без Markdown и только со ссылками из материалов.
func validatePost(post string, items []news.Item) []string {
	var problems []string
	if strings.TrimSpace(post) == "" {
		return []string{"пустой текст поста"}
	}
	if n := utf8.RuneCountInString(post); n > maxPostRunes {
		problems = append(problems, fmt.Sprintf("длина %d символов больше лимита %d", n, maxPostRunes))
	}
	for _, re := range mdLeftovers {
		if re.MatchString(post) {
			problems = append(problems, "в тексте осталась Markdown-разметка")
			break
		}
	}
	allowed := allowedLinks(items)
	seen := make(map[string]bool)
	for _, m := range urlPattern.FindAllString(post, -1) {
		link := trimURLSuffix(m)
		if allowed[linkKey(link)] || seen[link] {
			continue
		}
		seen[link] = true
		problems = append(problems, "ссылка не из источников: "+link)
	}
	return problems
}

func filterLinks(s string, allowed map[string]bool) string {
	return urlPattern.ReplaceAllStringFunc(s, func(m string) string {
		link := trimURLSuffix(m)
		suffix := m[len(link):]
		if allowed[linkKey(link)] {
			return link + suffix
		}
		return ""
	})
}

func allowedLinks(items []news.Item) map[string]bool {
	allowed := make(map[string]bool, len(items))
	for _, it := range items {
		if key := linkKey(it.Link); key != "" {
			allowed[key] = true
		}
	}
	return allowed
}

// linkKey нормализует ссылку для сравнения: схема и хост без учёта регистра,
// без фрагмента и завершающего слэша.
func linkKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return strings.TrimRight(raw, "/")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

// trimURLSuffix отрезает от найденной ссылки знаки препинания, которые
// модель могла поставить сразу после адреса.
func trimURLSuffix(u string) string {
	for len(u) > 0 {
		last := u[len(u)-1]
		switch last {
		case '.', ',', ';', ':', '!', '?', '»', '"', '\'':
			u = u[:len(u)-1]
		case ')':
			if strings.Count(u, "(") < strings.Count(u, ")") {
				u = u[:len(u)-1]
			} else {
				return u
			}
		default:
			return u
		}
	}
	return u
}

func tidyText(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blank := 0
	for _, line := range lines {
		line = strings.Join(strings.Fields(line), " ")
		if line == "" {
			blank++
			if blank > 1 || len(out) == 0 {
				continue
			}
			out = append(out, "")
			continue
		}
		blank = 0
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// truncatePost обрезает слишком длинный пост до лимита, стараясь не рвать
// слова и строки.
func truncatePost(s string) string {
	r := []rune(s)
	if len(r) <= maxPostRunes {
		return s
	}
	cut := r[:maxPostRunes-1]
	for i := len(cut) - 1; i > 0 && i > len(cut)-200; i-- {
		if cut[i] == '\n' || cut[i] == ' ' {
			return strings.TrimRight(string(cut[:i]), " \n") + "…"
		}
	}
	return strings.TrimRight(string(cut), " \n") + "…"
}
