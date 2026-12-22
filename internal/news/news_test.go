package news

import (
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

func TestSelect(t *testing.T) {
	now := time.Now()
	items := []Item{
		{Title: "Курс доллара снизился", Link: "https://e/1", Published: now},
		{Title: "Нейросети научились рисовать", Link: "https://e/2", Published: now.Add(-time.Hour)},
		{Title: "Нейросети научились рисовать", Link: "https://e/2", Published: now.Add(-time.Hour)}, // дубль
		{Title: "Старое про нейросети", Link: "https://e/3", Published: now.Add(-48 * time.Hour)},
		{Title: "Пропущенная новость про нейросети", Link: "https://e/4", Published: now},
		{Title: "Без ссылки", Link: "  "},
	}
	got := Select(items, "нейросети", 2, func(it Item) bool { return it.Link == "https://e/4" })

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
	got := Select(items, "нейросети", 5, nil)
	if len(got) != 2 || got[0].Link != "https://e/new" {
		t.Errorf("без совпадений по теме ожидался порядок по свежести: %+v", got)
	}
}
