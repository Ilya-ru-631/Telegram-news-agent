package writer

import (
	"strings"
	"testing"
	"unicode/utf8"

	"newsbot/internal/news"
)

func TestCleanPostRemovesMarkdownAndForeignLinks(t *testing.T) {
	items := []news.Item{{Title: "Новость", Link: "https://example.com/news"}}
	raw := "# **Важный заголовок**\n\n" +
		"Смотрите [подробности](https://example.com/news) и [фейк](https://evil.example/x).\n" +
		"Ещё ссылка: https://evil.example/y.\n" +
		"`код` и __выделение__ и *курсив*.\n"

	got := cleanPost(raw, items)
	for _, want := range []string{"Важный заголовок", "Смотрите подробности (https://example.com/news) и фейк.", "код", "выделение", "курсив"} {
		if !strings.Contains(got, want) {
			t.Errorf("в очищенном посте нет %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{"**", "evil.example", "```", "`", "__", "# "} {
		if strings.Contains(got, bad) {
			t.Errorf("в очищенном посте осталось %q:\n%s", bad, got)
		}
	}
	if problems := validatePost(got, items); len(problems) > 0 {
		t.Errorf("очищенный пост не прошёл проверку: %v\n%s", problems, got)
	}
}

func TestCleanPostTruncatesLongText(t *testing.T) {
	items := []news.Item{{Title: "Новость", Link: "https://example.com/news"}}
	raw := strings.Repeat("Очень длинная новость. ", 400) + "https://example.com/news"

	got := cleanPost(raw, items)
	if n := utf8.RuneCountInString(got); n > maxPostRunes {
		t.Fatalf("длина поста %d больше лимита %d", n, maxPostRunes)
	}
	if problems := validatePost(got, items); len(problems) > 0 {
		t.Errorf("обрезанный пост не прошёл проверку: %v", problems)
	}
}

func TestValidatePostDetectsProblems(t *testing.T) {
	items := []news.Item{{Title: "Новость", Link: "https://example.com/news"}}

	cases := []struct {
		name string
		post string
		want string
	}{
		{"пустой", "   \n", "пустой"},
		{"слишком длинный", strings.Repeat("я", maxPostRunes+1), "лимита"},
		{"Markdown", "**Заголовок** и [ссылка](https://example.com/news)", "Markdown"},
		{"блок кода", "Текст\n```go\nfmt.Println()\n```", "Markdown"},
		{"чужая ссылка", "Пост https://evil.example/x", "не из источников"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			problems := validatePost(tc.post, items)
			joined := strings.Join(problems, "; ")
			if !strings.Contains(joined, tc.want) {
				t.Errorf("validatePost = %v, ожидалось вхождение %q", problems, tc.want)
			}
		})
	}

	ok := "Заголовок\n\nТекст со ссылкой https://example.com/news."
	if problems := validatePost(ok, items); len(problems) > 0 {
		t.Errorf("корректный пост не прошёл проверку: %v", problems)
	}
}

func TestLinkKeyNormalizesURL(t *testing.T) {
	a := linkKey("HTTPS://Example.COM/news/#top")
	b := linkKey("https://example.com/news")
	if a != b {
		t.Errorf("linkKey не нормализованы: %q != %q", a, b)
	}
}
