package main

import (
	"sort"
	"strings"
)

type unknownEmoji struct {
	Name    string   `json:"name"`
	Similar []string `json:"similar"`
}

// checkEmoji reads a list of emoji (names, with or without colons, or the emoji
// themselves) separated by spaces or commas. Names come back the way messages show them.
func checkEmoji(text string) (names []string, unknown []unknownEmoji) {
	names, unknown = []string{}, []unknownEmoji{}
	seen := map[string]bool{}
	words := strings.FieldsFunc(text, func(r rune) bool { return r == ' ' || r == ',' || r == '\n' || r == '\t' })
	for _, w := range words {
		name := strings.ToLower(strings.Trim(w, ":"))
		if name == "" {
			continue
		}
		e, ok := nameToEmoji[name]
		if !ok {
			e = w
			if _, ok = emojiToName[w]; !ok {
				_, ok = emojiToName[strings.ReplaceAll(w, "\ufe0f", "")]
			}
		}
		if !ok {
			unknown = append(unknown, unknownEmoji{Name: w, Similar: similarEmoji(name)})
			continue
		}
		if n := emojiToNames(e); !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	return names, unknown
}

// similarEmoji suggests a few names that share a word with an unknown one, shortest first.
func similarEmoji(name string) []string {
	out := []string{}
	for _, part := range append([]string{name}, strings.Split(name, "_")...) {
		if len(part) < 3 {
			continue
		}
		var found []string
		for n := range nameToEmoji {
			if strings.Contains(n, part) {
				found = append(found, n)
			}
		}
		sort.Slice(found, func(i, j int) bool {
			if len(found[i]) != len(found[j]) {
				return len(found[i]) < len(found[j])
			}
			return found[i] < found[j]
		})
		out = append(out, found[:min(5, len(found))]...)
		if len(out) > 0 {
			break
		}
	}
	for i := range out {
		out[i] = ":" + out[i] + ":"
	}
	return out
}
