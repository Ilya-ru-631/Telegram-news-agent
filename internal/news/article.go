package news

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxArticleBytes   = 2 << 20 // защита от гигантских страниц
	maxArticleRunes   = 1500    // сколько текста статьи храним у новости
	minParagraphRunes = 30      // слишком короткие абзацы — обычно подписи и меню
	articleTimeout    = 8 * time.Second
)

var (
	commentRe    = regexp.MustCompile(`(?s)<!--.*?-->`)
	dropBlockRe  = regexp.MustCompile(`(?is)<(?:script|style|noscript|svg|nav|header|footer|aside|form|iframe)\b[^>]*>.*?</(?:script|style|noscript|svg|nav|header|footer|aside|form|iframe)\s*>`)
	articleRe    = regexp.MustCompile(`(?is)<article\b[^>]*>(.*?)</article>`)
	mainRe       = regexp.MustCompile(`(?is)<main\b[^>]*>(.*?)</main>`)
	bodyRe       = regexp.MustCompile(`(?is)<body\b[^>]*>(.*?)</body>`)
	paragraphRe  = regexp.MustCompile(`(?is)<p\b[^>]*>(.*?)</p>`)
	brRe         = regexp.MustCompile(`(?i)<br\s*/?>`)
	spacePunctRe = regexp.MustCompile(`\s+([.,;:!?…])`)
)

// FetchArticle загружает страницу по ссылке и извлекает основной текст:
// абзацы из <article>, <main> или <body> без скриптов, навигации и рекламы.
// Если страница недоступна или не UTF-8, возвращается ошибка — вызывающий
// код остаётся с кратким описанием из ленты.
func FetchArticle(ctx context.Context, client *http.Client, link string) (string, error) {
	if client == nil {
		client = http.DefaultClient
	}
	link = strings.TrimSpace(link)
	if !strings.HasPrefix(link, "http://") && !strings.HasPrefix(link, "https://") {
		return "", fmt.Errorf("неподдерживаемая ссылка %q", link)
	}

	reqCtx, cancel := context.WithTimeout(ctx, articleTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, link, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "news-approval-bot/1.0")
	req.Header.Set("Accept", "text/html, application/xhtml+xml;q=0.9, */*;q=0.1")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %s", resp.Status)
	}
	ctype := strings.ToLower(resp.Header.Get("Content-Type"))
	if ctype != "" && !strings.Contains(ctype, "html") {
		return "", fmt.Errorf("это не HTML (%s)", ctype)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArticleBytes))
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) {
		return "", errors.New("кодировка страницы не UTF-8")
	}
	text := extractArticleText(string(data))
	if text == "" {
		return "", errors.New("не удалось выделить текст статьи")
	}
	return text, nil
}

// EnrichArticles дополняет выбранные новости полным текстом статей.
// Ошибка по отдельной статье не фатальна: новость остаётся с описанием из ленты.
func EnrichArticles(ctx context.Context, client *http.Client, items []Item) []Item {
	out := append([]Item(nil), items...)
	for i := range out {
		if out[i].Link == "" {
			continue
		}
		text, err := FetchArticle(ctx, client, out[i].Link)
		if err != nil {
			log.Printf("полный текст %s: %v", out[i].Link, err)
			continue
		}
		out[i].Article = text
	}
	return out
}

func extractArticleText(page string) string {
	page = commentRe.ReplaceAllString(page, " ")
	page = dropBlockRe.ReplaceAllString(page, " ")

	region := page
	if m := articleRe.FindStringSubmatch(page); m != nil {
		region = m[1]
	} else if m := mainRe.FindStringSubmatch(page); m != nil {
		region = m[1]
	} else if m := bodyRe.FindStringSubmatch(page); m != nil {
		region = m[1]
	}

	var parts []string
	seen := make(map[string]struct{})
	for _, m := range paragraphRe.FindAllStringSubmatch(region, -1) {
		p := cleanParagraph(m[1])
		if utf8.RuneCountInString(p) < minParagraphRunes {
			continue
		}
		if isBoilerplate(p) {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		parts = append(parts, p)
	}
	return truncate(strings.Join(parts, "\n\n"), maxArticleRunes)
}

func cleanParagraph(raw string) string {
	raw = brRe.ReplaceAllString(raw, " ")
	raw = tagRe.ReplaceAllString(raw, " ")
	raw = html.UnescapeString(raw)
	text := strings.Join(strings.Fields(raw), " ")
	// После удаления тегов перед знаками препинания остаётся пробел.
	return spacePunctRe.ReplaceAllString(text, "$1")
}

func isBoilerplate(p string) bool {
	low := strings.ToLower(p)
	for _, marker := range []string{
		"читайте также",
		"подписывайтесь на",
		"мы используем cookie",
		"используются cookie",
		"на правах рекламы",
	} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}
