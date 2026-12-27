package channelmodules

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Normalize reduces a channel or category name to what it says: its letters and digits in lower
// case. Emoji, separators and decoration are dropped, and styled letters (𝗕𝗮𝗻𝗸, Ｂａｎｋ) are read as
// the plain ones. "🏦・Bank", "bank" and "「 BANK 」" are all "bank".
func Normalize(name string) string {
	var b strings.Builder
	for _, r := range norm.NFKC.String(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// Named is a channel or category as the matcher sees it.
type Named struct{ ID, Name string }

// Match is the outcome of looking for a type by name. Exactly one of the three holds: ID is set
// (one channel fits), Candidates has two or more (the owner has to choose), or both are empty.
type Match struct {
	ID         string
	Candidates []Named
}

// MatchChannel finds the channel that a type's official name or an alias describes. A channel
// carrying the official name wins over one carrying an alias; two of the same kind are never
// guessed between.
func (t ChannelType) MatchChannel(channels []Named) Match {
	return matchName(channels, Normalize(t.Name), t.Aliases)
}

// MatchCategory is MatchChannel for a category.
func (c Category) MatchCategory(categories []Named) Match {
	return matchName(categories, Normalize(c.Name), c.Aliases)
}

func matchName(all []Named, official string, aliases []string) Match {
	var exact, alias []Named
	for _, ch := range all {
		n := Normalize(ch.Name)
		if n == official {
			exact = append(exact, ch)
			continue
		}
		for _, a := range aliases {
			if n == a {
				alias = append(alias, ch)
				break
			}
		}
	}
	found := exact
	if len(found) == 0 {
		found = alias
	}
	switch len(found) {
	case 0:
		return Match{}
	case 1:
		return Match{ID: found[0].ID}
	}
	return Match{Candidates: found}
}
