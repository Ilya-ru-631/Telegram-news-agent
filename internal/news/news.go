// Package news загружает новости из RSS/Atom-лент, очищает их от HTML
// и отбирает самые релевантные теме.
package news

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Item — одна новость из ленты, уже очищенная от HTML.
type Item struct {
	Title     string    `json:"title"`
	Link      string    `json:"link"`
	Summary   string    `json:"summary,omitempty"`
	Source    string    `json:"source,omitempty"`
	Published time.Time `json:"published"`
}

const (
	maxFeedBytes     = 4 << 20 // защита от гигантских ответов
	maxSummaryRunes  = 200
	maxSummaryForLLM = 400
)

var tagRe = regexp.MustCompile(`(?s)<[^>]*>`)

// Fetch загружает все ленты. Ошибка отдельной ленты не фатальна:
// новости берутся из остальных, а сбойные ленты попадают в лог.
func Fetch(ctx context.Context, client *http.Client, feeds []string) ([]Item, error) {
	var all []Item
	var errs []error
	for _, feed := range feeds {
		items, err := fetchFeed(ctx, client, feed)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", feed, err))
			continue
		}
		all = append(all, items...)
	}
	if len(all) == 0 {
		if len(errs) > 0 {
			return nil, fmt.Errorf("ни одна лента не ответила: %w", errors.Join(errs...))
		}
		return nil, errors.New("ленты не содержат новостей")
	}
	for _, err := range errs {
		log.Printf("лента пропущена: %v", err)
	}
	return all, nil
}

func fetchFeed(ctx context.Context, client *http.Client, url string) ([]Item, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "news-approval-bot/1.0")
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml, text/xml, */*")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %s", resp.Status)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxFeedBytes))
	if err != nil {
		return nil, err
	}
	items, err := parseFeed(data)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, errors.New("в ленте нет подходящих записей")
	}
	return items, nil
}

// parseFeed поддерживает два самых распространённых формата: RSS 2.0 и Atom.
func parseFeed(data []byte) ([]Item, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")) // UTF-8 BOM

	var root struct {
		XMLName xml.Name
	}
	if err := xml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("разбор XML: %w", err)
	}

	switch root.XMLName.Local {
	case "rss":
		return parseRSS(data)
	case "feed":
		return parseAtom(data)
	default:
		return nil, fmt.Errorf("неизвестный формат ленты <%s>", root.XMLName.Local)
	}
}

type rssDoc struct {
	Channel struct {
		Title string `xml:"title"`
		Items []struct {
			Title       string `xml:"title"`
			Link        string `xml:"link"`
			Description string `xml:"description"`
			PubDate     string `xml:"pubDate"`
		} `xml:"item"`
	} `xml:"channel"`
}

func parseRSS(data []byte) ([]Item, error) {
	var doc rssDoc
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("разбор RSS: %w", err)
	}
	source := feedTitle(doc.Channel.Title)
	items := make([]Item, 0, len(doc.Channel.Items))
	for _, raw := range doc.Channel.Items {
		item := Item{
			Title:     cleanText(raw.Title),
			Link:      strings.TrimSpace(raw.Link),
			Summary:   truncate(cleanText(raw.Description), maxSummaryRunes),
			Source:    source,
			Published: parseDate(raw.PubDate),
		}
		if item.Title == "" || item.Link == "" {
			continue
		}
		items = append(items, item)
	}
	return items, nil
}

type atomDoc struct {
	Title   string `xml:"title"`
	Entries []struct {
		Title string `xml:"title"`
		Links []struct {
			Href string `xml:"href,attr"`
			Rel  string `xml:"rel,attr"`
		} `xml:"link"`
		Summary   string `xml:"summary"`
		Content   string `xml:"content"`
		Published string `xml:"published"`
		Updated   string `xml:"updated"`
	} `xml:"entry"`
}

func parseAtom(data []byte) ([]Item, error) {
	var doc atomDoc
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("разбор Atom: %w", err)
	}
	source := feedTitle(doc.Title)
	items := make([]Item, 0, len(doc.Entries))
	for _, raw := range doc.Entries {
		link := ""
		for _, l := range raw.Links {
			if l.Rel == "" || l.Rel == "alternate" {
				link = strings.TrimSpace(l.Href)
				break
			}
		}
		item := Item{
			Title:     cleanText(raw.Title),
			Link:      link,
			Summary:   truncate(cleanText(firstNonEmpty(raw.Summary, raw.Content)), maxSummaryRunes),
			Source:    source,
			Published: parseDate(firstNonEmpty(raw.Published, raw.Updated)),
		}
		if item.Title == "" || item.Link == "" {
			continue
		}
		items = append(items, item)
	}
	return items, nil
}

// Select убирает дубли и записи, отсеянные skip, ранжирует новости по
// релевантности теме и свежести и возвращает не больше limit штук.
func Select(items []Item, topic string, limit int, skip func(Item) bool) []Item {
	stems := topicStems(topic)

	type candidate struct {
		item  Item
		score int
	}

	seen := make(map[string]struct{}, len(items))
	candidates := make([]candidate, 0, len(items))
	for _, it := range items {
		key := linkKey(it.Link)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if skip != nil && skip(it) {
			continue
		}

		title := strings.ToLower(it.Title)
		summary := strings.ToLower(it.Summary)
		score := 0
		for _, stem := range stems {
			if strings.Contains(title, stem) {
				score += 2
			}
			if strings.Contains(summary, stem) {
				score++
			}
		}
		candidates = append(candidates, candidate{item: it, score: score})
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return candidates[i].item.Published.After(candidates[j].item.Published)
	})

	if limit > 0 && len(candidates) > limit {
		candidates = candidates[:limit]
	}
	out := make([]Item, len(candidates))
	for i, c := range candidates {
		out[i] = c.item
	}
	return out
}

// topicStems превращает тему в короткие основы слов: «нейросети» находят
// «нейросетей», «технологии» — «технологий». Это не морфология, а простая
// и предсказуемая эвристика по первым пяти буквам.
func topicStems(topic string) []string {
	var stems []string
	for _, word := range strings.Fields(strings.ToLower(topic)) {
		r := []rune(word)
		if len(r) > 5 {
			r = r[:5]
		}
		if len(r) < 3 {
			continue
		}
		stems = append(stems, string(r))
	}
	return stems
}

func linkKey(link string) string {
	return strings.ToLower(strings.TrimSpace(link))
}

// feedTitle чистит название ленты; некоторые ленты отдают его с двоеточием на конце.
func feedTitle(raw string) string {
	return strings.TrimRight(cleanText(raw), ": ")
}

// cleanText убирает HTML-теги, раскрывает сущности и схлопывает пробелы.
func cleanText(s string) string {
	s = tagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}

// parseDate понимает форматы дат из RSS 2.0 (RFC 822/1123) и Atom (RFC 3339).
// Если дата не распознана, возвращается нулевое время.
func parseDate(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		time.RFC3339,
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 MST",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t
		}
	}
	return time.Time{}
}

// truncate обрезает строку по рунам и добавляет многоточие, если что-то отрезано.
func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n == 1 {
		return "…"
	}
	return strings.TrimRight(string(r[:n-1]), " ") + "…"
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
