package news

import (
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Options — параметры отбора новостей.
type Options struct {
	Topic   string
	Limit   int
	MaxAge  time.Duration      // максимальный возраст новости; 0 — без ограничения
	Weights map[string]float64 // веса источников: домен или часть названия ленты
	Skip    func(Item) bool    // уже использованные новости
	Now     time.Time          // для тестов; нулевое значение — текущее время
}

// Select убирает дубли по ссылке, заголовку и похожести, отсеивает старые
// и уже использованные новости, ранжирует по релевантности теме с учётом
// свежести и веса источника и возвращает не больше Limit штук.
func Select(items []Item, opts Options) []Item {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	topic := keywordStems(opts.Topic)
	rules := weightRules(opts.Weights)

	type candidate struct {
		item  Item
		score float64
		title []string
	}
	seenLinks := make(map[string]struct{}, len(items))
	seenTitles := make(map[string]struct{}, len(items))
	candidates := make([]candidate, 0, len(items))

	for _, it := range items {
		it.Link = CanonicalLink(it.Link)
		if it.Link == "" {
			continue
		}
		if _, dup := seenLinks[strings.ToLower(it.Link)]; dup {
			continue
		}
		seenLinks[strings.ToLower(it.Link)] = struct{}{}
		if opts.Skip != nil && opts.Skip(it) {
			continue
		}
		if opts.MaxAge > 0 && !it.Published.IsZero() && now.Sub(it.Published) > opts.MaxAge {
			continue
		}

		title := keywordStems(it.Title)
		titleKey := strings.Join(title, " ")
		if titleKey == "" {
			titleKey = strings.ToLower(cleanText(it.Title))
		}
		if _, dup := seenTitles[titleKey]; dup {
			continue
		}
		similar := false
		for _, prev := range candidates {
			if isSimilarTitle(title, prev.title) {
				similar = true
				break
			}
		}
		if similar {
			continue
		}
		seenTitles[titleKey] = struct{}{}

		summary := keywordStems(it.Summary)
		hits := 0
		for _, stem := range topic {
			if contains(title, stem) {
				hits += 2
			}
			if contains(summary, stem) {
				hits++
			}
		}
		score := float64(hits) * sourceWeight(it, rules)
		candidates = append(candidates, candidate{item: it, score: score, title: title})
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return candidates[i].item.Published.After(candidates[j].item.Published)
	})

	if opts.Limit > 0 && len(candidates) > opts.Limit {
		candidates = candidates[:opts.Limit]
	}
	out := make([]Item, len(candidates))
	for i, c := range candidates {
		out[i] = c.item
	}
	return out
}

func contains(list []string, value string) bool {
	for _, s := range list {
		if s == value {
			return true
		}
	}
	return false
}

type weightRule struct {
	key    string
	weight float64
}

func weightRules(weights map[string]float64) []weightRule {
	if len(weights) == 0 {
		return nil
	}
	rules := make([]weightRule, 0, len(weights))
	for key, w := range weights {
		key = strings.ToLower(strings.TrimSpace(key))
		if key != "" && w > 0 {
			rules = append(rules, weightRule{key: key, weight: w})
		}
	}
	sort.Slice(rules, func(i, j int) bool {
		if len(rules[i].key) != len(rules[j].key) {
			return len(rules[i].key) > len(rules[j].key)
		}
		return rules[i].key < rules[j].key
	})
	return rules
}

// sourceWeight ищет вес по домену ссылки или по названию ленты; из нескольких
// совпадений побеждает самое длинное (самое конкретное) правило.
func sourceWeight(it Item, rules []weightRule) float64 {
	if len(rules) == 0 {
		return 1
	}
	source := strings.ToLower(it.Source)
	host := ""
	if u, err := url.Parse(it.Link); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	for _, r := range rules {
		if strings.Contains(source, r.key) || host == r.key || strings.HasSuffix(host, "."+r.key) {
			return r.weight
		}
	}
	return 1
}

// isSimilarTitle сравнивает заголовки по Жаккару на множествах основ слов.
// Порог 0.7 и минимум два общих слова не дают склеивать короткие заголовки.
func isSimilarTitle(a, b []string) bool {
	if len(a) < 2 || len(b) < 2 {
		return false
	}
	common := 0
	for _, s := range a {
		if contains(b, s) {
			common++
		}
	}
	if common < 2 {
		return false
	}
	return float64(common)/float64(len(a)+len(b)-common) >= 0.7
}

// keywordStems разбирает текст на значимые основы слов: нижний регистр,
// без стоп-слов, пунктуации и коротких слов.
func keywordStems(s string) []string {
	tokens := tokenize(s)
	out := make([]string, 0, len(tokens))
	seen := make(map[string]struct{}, len(tokens))
	for _, tok := range tokens {
		if _, stop := stopWords[tok]; stop {
			continue
		}
		st := stemWord(tok)
		if len([]rune(st)) < 2 {
			continue
		}
		if _, dup := seen[st]; dup {
			continue
		}
		seen[st] = struct{}{}
		out = append(out, st)
	}
	return out
}

func tokenize(s string) []string {
	var out []string
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else if b.Len() > 0 {
			out = append(out, b.String())
			b.Reset()
		}
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}

// ruEndings — основные падежные и родовые окончания русских слов. Порядок
// важен: длинные окончания проверяются раньше коротких.
var ruEndings = []string{
	"иями",
	"ями", "ами", "ого", "его", "ому", "ему", "ыми", "ими",
	"ией", "иям", "иях", "ием",
	"ой", "ей", "ий", "ый", "ая", "яя", "ое", "ее", "ие", "ые",
	"ов", "ев", "ах", "ях", "ом", "ем", "ую", "юю", "ых", "их",
	"ою", "ею", "ам", "ям", "ия", "ии", "ию", "ью", "ья", "ье",
	"а", "я", "о", "е", "ё", "и", "ы", "у", "ю", "ь",
}

// stemWord — простая и предсказуемая основа слова без морфологического
// словаря: отсекает типичные окончания, оставляя не меньше трёх букв.
func stemWord(word string) string {
	r := []rune(word)
	if len(r) <= 3 {
		return word
	}
	if isASCII(word) {
		for _, suffix := range []string{"ing", "ies", "ed", "es", "s"} {
			if !strings.HasSuffix(word, suffix) {
				continue
			}
			base := strings.TrimSuffix(word, suffix)
			if len([]rune(base)) < 3 {
				continue
			}
			if suffix == "ies" {
				return base + "y"
			}
			return base
		}
		return word
	}
	for _, suffix := range ruEndings {
		sr := []rune(suffix)
		if len(r)-len(sr) >= 3 && strings.HasSuffix(word, suffix) {
			return string(r[:len(r)-len(sr)])
		}
	}
	return word
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 128 {
			return false
		}
	}
	return true
}

// stopWords — служебные слова и местоимения, которые не должны влиять на
// релевантность и сравнение заголовков.
var stopWords = func() map[string]struct{} {
	list := []string{
		"и", "в", "во", "не", "что", "он", "на", "я", "с", "со", "как", "а", "то",
		"все", "она", "так", "его", "но", "да", "ты", "к", "у", "же", "вы", "за",
		"бы", "по", "только", "ее", "мне", "было", "вот", "от", "меня", "еще",
		"нет", "о", "из", "ему", "теперь", "когда", "даже", "ну", "вдруг", "ли",
		"если", "уже", "или", "ни", "быть", "был", "него", "до", "вас", "нибудь",
		"опять", "уж", "вам", "ведь", "там", "потом", "себя", "ничего", "ей",
		"может", "они", "тут", "где", "есть", "надо", "ней", "для", "мы", "тебя",
		"их", "чем", "была", "сам", "чтоб", "без", "будто", "чего", "раз", "тоже",
		"себе", "под", "будет", "тогда", "кто", "этот", "того", "потому", "этого",
		"какой", "совсем", "ним", "здесь", "этом", "один", "почти", "мой", "тем",
		"чтобы", "нее", "сейчас", "были", "куда", "зачем", "всех", "никогда",
		"можно", "при", "наконец", "два", "об", "другой", "хоть", "после", "над",
		"больше", "тот", "через", "эти", "нас", "про", "всего", "них", "какая",
		"много", "разве", "три", "эту", "моя", "впрочем", "хорошо", "свою", "этой",
		"перед", "иногда", "лучше", "чуть", "том", "нельзя", "такой", "им", "более",
		"всегда", "конечно", "всю", "между", "the", "a", "an", "and", "or", "of",
		"to", "in", "on", "for", "with", "is", "are", "was", "were", "be", "by",
		"at", "from", "as", "this", "that", "it", "its",
	}
	m := make(map[string]struct{}, len(list))
	for _, w := range list {
		m[w] = struct{}{}
	}
	return m
}()
