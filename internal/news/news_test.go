package news

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const sampleRSS = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<title>Пример Новостей: </title>
<item>
  <title><![CDATA[Вышел Go 1.30]]></title>
  <link>https://example.com/go?utm=1&amp;x=2</link>
  <description><![CDATA[<p>Команда Go &laquo;выпустила&raquo; релиз.</p>]]></description>
  <pubDate>Tue, 22 Dec 2026 10:00:00 +0300</pubDate>
</item>
<item>
  <title>Без ссылки</title>
  <description>Такой элемент должен быть отброшен.</description>
</item>
</channel></rss>`

func TestParseFeedRSS(t *testing.T) {
	items, err := parseFeed([]byte(sampleRSS))
	if err != nil {
		t.Fatalf("parseFeed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("получено %d элементов, ожидался 1", len(items))
	}
	it := items[0]
	if it.Title != "Вышел Go 1.30" {
		t.Errorf("Title = %q", it.Title)
	}
	if it.Link != "https://example.com/go?utm=1&x=2" {
		t.Errorf("Link = %q", it.Link)
	}
	if it.Summary != "Команда Go «выпустила» релиз." {
		t.Errorf("Summary = %q", it.Summary)
	}
	if it.Source != "Пример Новостей" {
		t.Errorf("Source = %q", it.Source)
	}
	want := time.Date(2026, 12, 22, 7, 0, 0, 0, time.UTC)
	if !it.Published.Equal(want) {
		t.Errorf("Published = %s, ожидалось %s", it.Published, want)
	}
}

const sampleAtom = `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Atom Example</title>
  <entry>
    <title>Новость из Atom</title>
    <link rel="self" href="https://example.com/self/1"/>
    <link rel="alternate" href="https://example.com/news/1"/>
    <summary>Коротко о главном.</summary>
    <updated>2026-12-22T09:30:00Z</updated>
  </entry>
</feed>`

func TestParseFeedAtom(t *testing.T) {
	items, err := parseFeed([]byte(sampleAtom))
	if err != nil {
		t.Fatalf("parseFeed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("получено %d элементов, ожидался 1", len(items))
	}
	it := items[0]
	if it.Title != "Новость из Atom" || it.Link != "https://example.com/news/1" {
		t.Errorf("неожиданная запись: %+v", it)
	}
	if it.Summary != "Коротко о главном." || it.Source != "Atom Example" {
		t.Errorf("неожиданные Summary/Source: %+v", it)
	}
	want := time.Date(2026, 12, 22, 9, 30, 0, 0, time.UTC)
	if !it.Published.Equal(want) {
		t.Errorf("Published = %s, ожидалось %s", it.Published, want)
	}
}

func TestParseFeedRejectsUnknownFormat(t *testing.T) {
	if _, err := parseFeed([]byte(`<html><body>не лента</body></html>`)); err == nil {
		t.Fatal("ожидалась ошибка для неизвестного формата")
	}
}

func TestCanonicalLink(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{
			"https://www.Example.com:443/news/1/?utm_source=tg&utm_medium=social&id=7&fbclid=abc#top",
			"https://example.com/news/1?id=7",
		},
		{
			"http://example.com:80/a?b=2&a=1",
			"http://example.com/a?a=1&b=2",
		},
		{
			"https://example.com:8443/a",
			"https://example.com:8443/a",
		},
		{
			"https://redirect.example.com/redirect?url=https%3A%2F%2Fwww.example.com%2Farticle%2F%3Futm_source%3Drss",
			"https://example.com/article",
		},
		{
			"https://l.example.com/l.php?u=https%3A%2F%2Fexample.com%2Fpost%2F",
			"https://example.com/post",
		},
		{
			"https://example.com/news?id=1&utm=keep",
			"https://example.com/news?id=1&utm=keep",
		},
		{"  ", ""},
	}
	for _, tc := range cases {
		if got := CanonicalLink(tc.raw); got != tc.want {
			t.Errorf("CanonicalLink(%q) = %q, ожидалось %q", tc.raw, got, tc.want)
		}
	}
}

func TestParseFeedCanonicalizesLinks(t *testing.T) {
	feed := `<?xml version="1.0"?><rss version="2.0"><channel><title>Лента</title><item>
<title>Новость</title>
<link>https://www.Example.com/news/1/?utm_source=rss&amp;id=5#part</link>
</item></channel></rss>`
	items, err := parseFeed([]byte(feed))
	if err != nil {
		t.Fatalf("parseFeed: %v", err)
	}
	if len(items) != 1 || items[0].Link != "https://example.com/news/1?id=5" {
		t.Errorf("ссылка не канонизирована: %+v", items)
	}
}

func TestSelect(t *testing.T) {
	now := time.Now()
	items := []Item{
		{Title: "Курс доллара снизился", Link: "https://e/1", Published: now},
		{Title: "Нейросети научились рисовать", Link: "https://e/2", Published: now.Add(-time.Hour)},
		{Title: "Нейросети научились рисовать", Link: "https://e/2/?utm_source=rss", Published: now.Add(-time.Hour)}, // дубль после канонизации
		{Title: "Старое про нейросети", Link: "https://e/3", Published: now.Add(-48 * time.Hour)},
		{Title: "Пропущенная новость про нейросети", Link: "https://e/4", Published: now},
		{Title: "Без ссылки", Link: "  "},
	}
	got := Select(items, Options{
		Topic:  "нейросети",
		Limit:  2,
		MaxAge: 72 * time.Hour,
		Now:    now,
		Skip:   func(it Item) bool { return strings.HasPrefix(it.Link, "https://e/4") },
	})

	if len(got) != 2 {
		t.Fatalf("получено %d новостей, ожидалось 2", len(got))
	}
	if got[0].Link != "https://e/2" || got[1].Link != "https://e/3" {
		t.Errorf("неверный порядок или состав: %q, %q", got[0].Link, got[1].Link)
	}
}

func TestSelectWithoutMatchesFallsBackToFreshness(t *testing.T) {
	now := time.Now()
	items := []Item{
		{Title: "Старая новость", Link: "https://e/old", Published: now.Add(-2 * time.Hour)},
		{Title: "Свежая новость", Link: "https://e/new", Published: now},
	}
	got := Select(items, Options{Topic: "нейросети", Limit: 5, Now: now})
	if len(got) != 2 || got[0].Link != "https://e/new" {
		t.Errorf("без совпадений по теме ожидался порядок по свежести: %+v", got)
	}
}

func TestSelectStemmingAndAge(t *testing.T) {
	now := time.Now()
	items := []Item{
		{Title: "Нейросетей становится больше", Link: "https://e/1", Published: now.Add(-time.Hour)},
		{Title: "Нейросети рисуют", Link: "https://e/2", Published: now.Add(-2 * time.Hour)},
		{Title: "Очень старые нейросети", Link: "https://e/3", Published: now.Add(-100 * time.Hour)},
		{Title: "Курс доллара снизился", Link: "https://e/4", Published: now},
	}
	got := Select(items, Options{Topic: "нейросети", Limit: 10, MaxAge: 72 * time.Hour, Now: now})
	if len(got) != 3 || got[0].Link != "https://e/1" || got[1].Link != "https://e/2" {
		t.Fatalf("основа «нейросет» не нашла словоформы или старый материал не отсеян: %+v", got)
	}
	for _, it := range got {
		if it.Link == "https://e/3" {
			t.Error("новость старше MaxAge попала в подборку")
		}
	}

	credit := Select([]Item{{Title: "Ставка по кредитам выросла", Link: "https://e/5", Published: now}},
		Options{Topic: "кредит", Now: now})
	if len(credit) != 1 {
		t.Errorf("тема «кредит» не нашла «кредитам»: %+v", credit)
	}
}

func TestSelectDeduplicatesTitlesAndSimilar(t *testing.T) {
	now := time.Now()
	items := []Item{
		{Title: "Apple представила новый iPhone", Link: "https://a/1", Published: now},
		{Title: "Apple представила новый iPhone", Link: "https://b/1", Published: now.Add(-time.Minute)},
		{Title: "Apple представила новый iPhone 18", Link: "https://b/2", Published: now.Add(-2 * time.Minute)},
		{Title: "Microsoft представила новый Surface", Link: "https://c/1", Published: now.Add(-time.Hour)},
	}
	got := Select(items, Options{Topic: "технологии", Limit: 10, Now: now})
	if len(got) != 2 {
		t.Fatalf("ожидались 2 уникальные новости, получено %d: %+v", len(got), got)
	}
	if got[0].Link != "https://a/1" || got[1].Link != "https://c/1" {
		t.Errorf("дубли заголовков удалены неверно: %+v", got)
	}
}

func TestSelectWeightsSource(t *testing.T) {
	now := time.Now()
	items := []Item{
		{
			Title: "Технологии: итоги недели", Summary: "Главное о технологиях",
			Source: "Хабр", Link: "https://habr.com/ru/news/1", Published: now,
		},
		{
			Title: "Технологии: новый гаджет", Summary: "Коротко без ключевых слов",
			Source: "3DNews", Link: "https://3dnews.ru/news/2", Published: now.Add(-time.Minute),
		},
	}
	// Без весов побеждает новость с совпадением и в заголовке, и в описании.
	plain := Select(items, Options{Topic: "технологии", Limit: 10, Now: now})
	if len(plain) != 2 || plain[0].Link != "https://habr.com/ru/news/1" {
		t.Fatalf("без весов порядок неожиданный: %+v", plain)
	}
	// Вес 3dnews.ru=2 поднимает её выше: 2 совпадения * 2 = 4 против 3 * 1.
	weighted := Select(items, Options{
		Topic:   "технологии",
		Limit:   10,
		Now:     now,
		Weights: map[string]float64{"3dnews.ru": 2},
	})
	if len(weighted) != 2 || weighted[0].Link != "https://3dnews.ru/news/2" {
		t.Fatalf("вес источника не учтён: %+v", weighted)
	}
}

func TestSourceWeightMatchesSourceName(t *testing.T) {
	rules := weightRules(map[string]float64{"Хабр": 1.5})
	it := Item{Source: "Хабр", Link: "https://example.com/1"}
	if got := sourceWeight(it, rules); got != 1.5 {
		t.Errorf("sourceWeight = %v, ожидалось 1.5", got)
	}
	if got := sourceWeight(Item{Source: "Другое", Link: "https://example.com/1"}, rules); got != 1 {
		t.Errorf("sourceWeight без совпадения = %v, ожидалось 1", got)
	}
}

const searchResultRSS = `<?xml version="1.0"?><rss version="2.0"><channel><title>Поиск</title><item>
<title>Нейросети научились писать код</title>
<link>https://example.com/ai?utm_source=search&amp;id=1</link>
<description>Кратко о нейросетях.</description>
</item></channel></rss>`

func TestFetchLoadsSearchFeeds(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fixed":
			_, _ = w.Write([]byte(sampleRSS))
		case "/search":
			gotQuery = r.URL.Query().Get("q")
			_, _ = w.Write([]byte(searchResultRSS))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	items, err := Fetch(context.Background(), srv.Client(), FetchOptions{
		Feeds:       []string{srv.URL + "/fixed"},
		SearchFeeds: []string{srv.URL + "/search?q={query}&hl=ru"},
		Topic:       "нейросети",
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if gotQuery != "нейросети" {
		t.Errorf("поисковая лента получила q=%q, ожидалось «нейросети»", gotQuery)
	}
	if len(items) != 2 {
		t.Fatalf("получено %d новостей, ожидалось 2", len(items))
	}
	found := false
	for _, it := range items {
		if it.Link == "https://example.com/ai?id=1" && it.Source == "Поиск" {
			found = true
		}
	}
	if !found {
		t.Errorf("новость из поисковой ленты не найдена или ссылка не канонизирована: %+v", items)
	}
}

func TestFetchToleratesBrokenSearchFeed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fixed" {
			_, _ = w.Write([]byte(sampleRSS))
			return
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	items, err := Fetch(context.Background(), srv.Client(), FetchOptions{
		Feeds:       []string{srv.URL + "/fixed"},
		SearchFeeds: []string{srv.URL + "/search?q={query}"},
		Topic:       "нейросети",
	})
	if err != nil {
		t.Fatalf("сбой поисковой ленты не должен быть фатальным: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("получено %d новостей, ожидалась 1 из рабочей ленты", len(items))
	}
}

const sampleArticleHTML = `<!DOCTYPE html>
<html><head><title>Статья</title><style>.x{color:red}</style></head>
<body>
<header><p>Меню сайта — очень длинный текст, который не должен попасть в статью.</p></header>
<nav><a href="/">Главная</a></nav>
<article>
  <h1>Заголовок статьи</h1>
  <p>Короткий.</p>
  <p>Первый абзац статьи с достаточно длинным текстом &laquo;о главном&raquo;.</p>
  <p>Читайте также: другой материал, который нам не нужен в тексте.</p>
  <p>Второй абзац статьи, в котором есть <b>важные</b> подробности и <a href="/x">ссылка</a>.</p>
  <p>Второй абзац статьи, в котором есть важные подробности и ссылка.</p>
  <script>alert("не текст");</script>
</article>
</body></html>`

func TestFetchArticle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/good":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(sampleArticleHTML))
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/cp1251":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte{0xff, 0xfe, 0x00})
		case "/empty":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><p>Мало.</p></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	text, err := FetchArticle(context.Background(), srv.Client(), srv.URL+"/good")
	if err != nil {
		t.Fatalf("FetchArticle: %v", err)
	}
	for _, want := range []string{
		"Первый абзац статьи с достаточно длинным текстом «о главном».",
		"Второй абзац статьи, в котором есть важные подробности и ссылка.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("в тексте статьи нет %q:\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"Меню сайта", "Читайте также", "не текст", "Короткий"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("в текст статьи попало лишнее %q:\n%s", unwanted, text)
		}
	}
	if n := strings.Count(text, "Второй абзац статьи"); n != 1 {
		t.Errorf("повторяющийся абзац не убран: %d раз", n)
	}

	for _, path := range []string{"/missing", "/json", "/cp1251", "/empty"} {
		if got, err := FetchArticle(context.Background(), srv.Client(), srv.URL+path); err == nil {
			t.Errorf("FetchArticle(%s) вернул текст %q без ошибки", path, got)
		}
	}
	if _, err := FetchArticle(context.Background(), srv.Client(), "file:///etc/passwd"); err == nil {
		t.Error("ожидалась ошибка для неподдерживаемой схемы ссылки")
	}
}

func TestEnrichArticles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/good" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(sampleArticleHTML))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	items := []Item{
		{Title: "Хорошая", Link: srv.URL + "/good", Summary: "Кратко"},
		{Title: "Плохая", Link: srv.URL + "/bad", Summary: "Запасное описание"},
	}
	got := EnrichArticles(context.Background(), srv.Client(), items)
	if len(got) != 2 {
		t.Fatalf("получено %d новостей", len(got))
	}
	if !strings.Contains(got[0].Article, "Первый абзац статьи") || got[0].Summary != "Кратко" {
		t.Errorf("текст хорошей статьи не извлечён: %+v", got[0])
	}
	if got[1].Article != "" || got[1].Summary != "Запасное описание" {
		t.Errorf("при сбое должно остаться описание из ленты: %+v", got[1])
	}
	if items[0].Article != "" {
		t.Error("EnrichArticles изменил исходный срез")
	}
}

func TestStemWordAndKeywords(t *testing.T) {
	cases := map[string]string{
		"нейросети":    "нейросет",
		"нейросетей":   "нейросет",
		"нейросетями":  "нейросет",
		"технологиями": "технолог",
		"кредитам":     "кредит",
		"кредит":       "кредит",
		"technologies": "technology",
		"technology":   "technology",
		"ии":           "ии",
	}
	for word, want := range cases {
		if got := stemWord(word); got != want {
			t.Errorf("stemWord(%q) = %q, ожидалось %q", word, got, want)
		}
	}
	got := keywordStems("Новости и технологии, 2026!")
	want := []string{"новост", "технолог", "2026"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("keywordStems = %v, ожидалось %v", got, want)
	}
}
