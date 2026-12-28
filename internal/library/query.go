package library

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// The search language, close enough to ErsatzTV's that its searches can be pasted:
//
//	type:episode AND show_title:"Futurama" AND NOT season_number:0
//	tag:COMMERCIALS AND (tag:Apple OR tag:GTA) AND minutes:[0 TO 2]
//
// Words next to each other must all match. A bare word looks in titles, shows and tags.

// Matcher reports whether an item matches a query.
type Matcher func(*Item) bool

// Normalize keeps letters and digits, lowercased, with single spaces; apostrophes vanish.
func Normalize(s string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		case r == '\'' || r == '’' || r == '‘':
		default:
			space = true
		}
	}
	return b.String()
}

type token struct {
	text   string
	quoted bool
	field  string // for field:value
}

// Parse compiles a query. An empty one is an error: a channel of everything is rarely meant.
func Parse(query string) (Matcher, error) {
	tokens, err := lex(query)
	if err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, fmt.Errorf("the search is empty")
	}
	p := &parser{tokens: tokens}
	m, err := p.or()
	if err != nil {
		return nil, err
	}
	if p.pos < len(p.tokens) {
		return nil, fmt.Errorf("unexpected %q in the search", p.tokens[p.pos].text)
	}
	return m, nil
}

func lex(q string) ([]token, error) {
	var out []token
	r := []rune(q)
	readValue := func(i int) (string, bool, int, error) {
		if i < len(r) && (r[i] == '"' || r[i] == '[') {
			end := '"'
			if r[i] == '[' {
				end = ']'
			}
			start := i
			for i++; i < len(r) && r[i] != end; i++ {
			}
			if i >= len(r) {
				return "", false, i, fmt.Errorf("%q is never closed in the search", string(r[start]))
			}
			if end == ']' {
				return string(r[start : i+1]), false, i + 1, nil
			}
			return string(r[start+1 : i]), true, i + 1, nil
		}
		start := i
		for i < len(r) && !unicode.IsSpace(r[i]) && r[i] != '(' && r[i] != ')' && r[i] != ':' {
			i++
		}
		return string(r[start:i]), false, i, nil
	}
	for i := 0; i < len(r); {
		switch {
		case unicode.IsSpace(r[i]):
			i++
			continue
		case r[i] == '(' || r[i] == ')':
			out = append(out, token{text: string(r[i])})
			i++
			continue
		case (r[i] == '-' || r[i] == '!') && i+1 < len(r) && !unicode.IsSpace(r[i+1]):
			out = append(out, token{text: "NOT"})
			i++
			continue
		}
		at := i
		text, quoted, next, err := readValue(i)
		if err != nil {
			return nil, err
		}
		i = next
		if !quoted && i < len(r) && r[i] == ':' && text != "" {
			value, q, next, err := readValue(i + 1)
			if err != nil {
				return nil, err
			}
			if value == "" {
				return nil, fmt.Errorf("%s: needs a value", text)
			}
			out = append(out, token{text: value, quoted: q, field: strings.ToLower(text)})
			i = next
			continue
		}
		if i == at {
			return nil, fmt.Errorf("unexpected %q in the search", string(r[i]))
		}
		out = append(out, token{text: text, quoted: quoted})
	}
	return out, nil
}

type parser struct {
	tokens []token
	pos    int
}

func (p *parser) is(word string) bool {
	if p.pos >= len(p.tokens) {
		return false
	}
	t := p.tokens[p.pos]
	return !t.quoted && t.field == "" && t.text == word
}

func (p *parser) or() (Matcher, error) {
	left, err := p.and()
	if err != nil {
		return nil, err
	}
	for p.is("OR") || p.is("||") {
		p.pos++
		right, err := p.and()
		if err != nil {
			return nil, err
		}
		l := left
		left = func(x *Item) bool { return l(x) || right(x) }
	}
	return left, nil
}

func (p *parser) and() (Matcher, error) {
	left, err := p.not()
	if err != nil {
		return nil, err
	}
	for p.pos < len(p.tokens) && !p.is("OR") && !p.is("||") && !p.is(")") {
		if p.is("AND") || p.is("&&") {
			p.pos++
		}
		right, err := p.not()
		if err != nil {
			return nil, err
		}
		l := left
		left = func(x *Item) bool { return l(x) && right(x) }
	}
	return left, nil
}

func (p *parser) not() (Matcher, error) {
	if p.is("NOT") {
		p.pos++
		m, err := p.not()
		if err != nil {
			return nil, err
		}
		return func(x *Item) bool { return !m(x) }, nil
	}
	if p.is("(") {
		p.pos++
		m, err := p.or()
		if err != nil {
			return nil, err
		}
		if !p.is(")") {
			return nil, fmt.Errorf("a ( is never closed in the search")
		}
		p.pos++
		return m, nil
	}
	if p.pos >= len(p.tokens) || p.is(")") || p.is("AND") || p.is("OR") {
		return nil, fmt.Errorf("the search ends or joins too early")
	}
	t := p.tokens[p.pos]
	p.pos++
	return term(t)
}

func term(t token) (Matcher, error) {
	has := phrase(t)
	switch t.field {
	case "":
		return func(x *Item) bool { return has(x.words.title) || has(x.words.show) || anyOf(x.words.tags, has) }, nil
	case "title":
		// An episode is also found by its show's title, as searching for a show means all of it.
		return func(x *Item) bool { return has(x.words.title) || has(x.words.show) }, nil
	case "episode_title":
		return func(x *Item) bool { return x.Kind == Episode && has(x.words.title) }, nil
	case "show_title", "show":
		return func(x *Item) bool { return has(x.words.show) }, nil
	case "tag":
		return func(x *Item) bool { return anyOf(x.words.tags, has) }, nil
	case "genre":
		return func(x *Item) bool { return anyOf(x.words.genres, has) }, nil
	case "type":
		kind := strings.ToLower(t.text)
		switch kind {
		case "show":
			kind = Episode
		case "other_video", "video", "music_video":
			kind = Clip
		case Movie, Episode, Clip:
		default:
			return nil, fmt.Errorf("type: is movie, episode or clip, not %q", t.text)
		}
		return func(x *Item) bool { return x.Kind == kind }, nil
	case "minutes":
		return number(t, func(x *Item) (int, bool) { return x.Minutes(), true })
	case "season_number", "season":
		return number(t, func(x *Item) (int, bool) { return x.Season, x.Kind == Episode })
	case "episode_number", "episode":
		return number(t, func(x *Item) (int, bool) { return x.Episode, x.Kind == Episode })
	case "year":
		return number(t, func(x *Item) (int, bool) {
			if len(x.Date) < 4 {
				return 0, false
			}
			y, err := strconv.Atoi(x.Date[:4])
			return y, err == nil
		})
	case "release_date", "date":
		return number(t, func(x *Item) (int, bool) {
			d, err := strconv.Atoi(strings.ReplaceAll(x.Date, "-", ""))
			return d, err == nil
		})
	}
	return nil, fmt.Errorf("the search doesn't know %q (use type, title, show_title, episode_title, tag, genre, minutes, season_number, episode_number, year or release_date)", t.field)
}

func anyOf(list []string, has func(string) bool) bool {
	for _, v := range list {
		if has(v) {
			return true
		}
	}
	return false
}

// phrase matches whole words in order; an unquoted word may end in * for "starts with".
func phrase(t token) func(string) bool {
	prefix := !t.quoted && strings.HasSuffix(t.text, "*")
	want := Normalize(t.text)
	if want == "" {
		return func(string) bool { return prefix }
	}
	want = " " + want
	if !prefix {
		want += " "
	}
	return func(s string) bool { return strings.Contains(" "+s+" ", want) }
}

func number(t token, value func(*Item) (int, bool)) (Matcher, error) {
	lo, hi := 0, int(^uint(0)>>1)
	parse := func(s string, open int) (int, error) {
		if s == "*" {
			return open, nil
		}
		n, err := strconv.Atoi(strings.ReplaceAll(s, "-", ""))
		if err != nil {
			return 0, fmt.Errorf("%s: needs a number or [a TO b], not %q", t.field, t.text)
		}
		return n, nil
	}
	var err error
	if strings.HasPrefix(t.text, "[") {
		parts := strings.Fields(strings.Trim(t.text, "[]"))
		if len(parts) != 3 || !strings.EqualFold(parts[1], "to") {
			return nil, fmt.Errorf("%s: needs a number or [a TO b], not %q", t.field, t.text)
		}
		if lo, err = parse(parts[0], lo); err != nil {
			return nil, err
		}
		if hi, err = parse(parts[2], hi); err != nil {
			return nil, err
		}
	} else {
		if lo, err = parse(t.text, lo); err != nil {
			return nil, err
		}
		hi = lo
	}
	return func(x *Item) bool {
		n, ok := value(x)
		return ok && lo <= n && n <= hi
	}, nil
}
