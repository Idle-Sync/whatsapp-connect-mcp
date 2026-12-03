package feedback

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// A feedback report ends up on a public issue tracker, so everything an
// agent writes into one passes through redact first. The agent is told not
// to include private details, but a model quoting an error message or
// retelling what it was doing will carry them along without meaning to;
// the preview the user approves is the second line of defence, and this is
// the first.
//
// What is caught by shape: WhatsApp JIDs, email addresses, phone numbers,
// filesystem paths, and credentials. What is caught by lookup: the names
// of chats and contacts the caller passes in. Free-form message text has
// no shape to catch, which is why the tool description forbids quoting it
// and the user sees the exact text before anything is posted.

var (
	jidPattern   = regexp.MustCompile(`[\w.+-]+@(?:s\.whatsapp\.net|g\.us|lid|broadcast|newsletter|c\.us)\b`)
	emailPattern = regexp.MustCompile(`[\w.+-]+@[\w-]+(?:\.[\w-]+)+`)
	// Credentials: GitHub tokens by prefix, then any long unbroken run of
	// hex or base64 characters (not "/", so a URL path is left alone),
	// which covers bearer tokens, draft tokens and session keys without
	// knowing their format.
	githubTokenPattern = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`)
	longSecretPattern  = regexp.MustCompile(`\b[A-Za-z0-9+_=-]{32,}\b`)
	// Paths: absolute Unix paths, home-relative paths and Windows drive
	// paths. A Unix path must start the text or follow any character that
	// cannot be part of a word or a path, so the "/" in "and/or" is left
	// alone while a path in backticks, after a comma or straight after a
	// colon is caught. The one thing after a colon that is not a path is
	// a web URL's "//", which replacePaths lets through; file URLs are
	// taken out whole by fileURLPattern first. Commas and semicolons may
	// sit inside a path; one that ends it is punctuation and is kept.
	unixPathPattern    = regexp.MustCompile("(^|[^\\w/.~-])((?:~|/)[^\\s\"'`()\\[\\]<>]*/[^\\s\"'`()\\[\\]<>]*)")
	fileURLPattern     = regexp.MustCompile("(?i)\\bfile:/[^\\s\"'`<>]*")
	windowsPathPattern = regexp.MustCompile("\\b[A-Za-z]:[\\\\/][^\\s\"'`<>]*")
	// Phone numbers: a run of digits with the separators people write
	// them with. Whether a match is a phone number is decided by
	// redactor.phone, which counts digits and lets dates through.
	phoneCandidatePattern = regexp.MustCompile(`\+?\d[\d ().-]{5,}\d`)
	isoDatePattern        = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)
)

// Placeholders substituted for what redact removes. They name the kind of
// thing that was there, so a maintainer reading the issue can still follow
// the report.
const (
	placeholderJID   = "[jid]"
	placeholderEmail = "[email]"
	placeholderToken = "[token]"
	placeholderPath  = "[path]"
	placeholderPhone = "[phone]"
	placeholderName  = "[name]"
)

// minNameLen is the shortest chat or contact name redact looks for. One-
// and two-letter names would match inside ordinary words.
const minNameLen = 3

// notNameParts are words never taken out as a part of a person's name, so
// a contact saved as "The Corner Shop" cannot blank "the" from a report.
// Only words that are no one's name belong here: each entry is a gap.
var notNameParts = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true, "into": true,
	"this": true, "that": true, "not": true, "are": true, "was": true, "were": true,
}

// redactor removes private details from free text, counting what it
// removed so the preview can say so.
type redactor struct {
	// names match case-insensitively on whole words, longest name first,
	// so "Ann Lee" is replaced before "Ann".
	names []*regexp.Regexp
	count int
}

// newRedactor builds a redactor for chat names (replaced where they
// appear in full) and people's names (replaced in full and also by each
// part of them: "Priya Shah" also takes out "Priya" and "Shah", since a
// report saying "Priya's messages" names her just as well). Group and
// chat names are not split, because their parts are ordinary words such
// as "Family" or "Team". Parts skip notNameParts.
func newRedactor(names, people []string) *redactor {
	all := append([]string(nil), names...)
	for _, p := range people {
		all = append(all, p)
		for _, w := range strings.FieldsFunc(p, func(r rune) bool { return !unicode.IsLetter(r) }) {
			if !notNameParts[strings.ToLower(w)] {
				all = append(all, w)
			}
		}
	}
	seen := make(map[string]bool, len(all))
	kept := make([]string, 0, len(all))
	for _, n := range all {
		n = strings.TrimSpace(n)
		key := strings.ToLower(n)
		if len([]rune(n)) < minNameLen || seen[key] {
			continue
		}
		seen[key] = true
		kept = append(kept, n)
	}
	sort.Slice(kept, func(i, j int) bool { return len(kept[i]) > len(kept[j]) })
	r := &redactor{}
	for _, n := range kept {
		// Matching on the original text, never on a lowercased copy: some
		// letters change byte length when lowercased, and positions found
		// in a copy would cut the original in the wrong place.
		r.names = append(r.names, regexp.MustCompile("(?i)"+regexp.QuoteMeta(n)))
	}
	return r
}

// text returns s with every private detail replaced by its placeholder.
// The order matters: JIDs before emails (a JID is shaped like one), tokens
// before paths and phone numbers (a token may contain "/" or digit runs).
// A phone number's opening bracket stays behind: "([phone]".
func (r *redactor) text(s string) string {
	s = r.replace(jidPattern, s, placeholderJID)
	s = r.replace(emailPattern, s, placeholderEmail)
	s = r.replace(githubTokenPattern, s, placeholderToken)
	s = r.replaceFunc(longSecretPattern, s, func(m string) string {
		// A long run of letters alone is a word (or a tool name), not a
		// secret: require a digit, which every token format here has.
		if !strings.ContainsFunc(m, unicode.IsDigit) {
			return m
		}
		return placeholderToken
	})
	// Windows paths first: "C:/Users/x" also has the shape of a Unix path
	// after a colon, which would leave the drive letter behind.
	s = r.replace(fileURLPattern, s, placeholderPath)
	s = r.replace(windowsPathPattern, s, placeholderPath)
	s = r.replacePaths(s)
	s = phoneCandidatePattern.ReplaceAllStringFunc(s, r.phone)
	for _, re := range r.names {
		s = r.replaceName(s, re)
	}
	return s
}

// phone redacts a digit run that is a phone number: at least seven
// digits. A run that starts with an ISO date keeps the date and is
// judged on what follows it, since the separators a phone number is
// written with also join a date to the number after it.
func (r *redactor) phone(m string) string {
	if date := isoDatePattern.FindString(m); date != "" {
		rest := m[len(date):]
		trimmed := strings.TrimLeft(rest, " .-")
		if trimmed == "" {
			return m
		}
		gap := rest[:len(rest)-len(trimmed)]
		return date + gap + phoneCandidatePattern.ReplaceAllStringFunc(trimmed, r.phone)
	}
	digits := 0
	for _, c := range m {
		if c >= '0' && c <= '9' {
			digits++
		}
	}
	if digits < 7 {
		return m
	}
	r.count++
	return placeholderPhone
}

func (r *redactor) replace(re *regexp.Regexp, s, placeholder string) string {
	return r.replaceFunc(re, s, func(string) string { return placeholder })
}

func (r *redactor) replaceFunc(re *regexp.Regexp, s string, f func(string) string) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		out := f(m)
		if out != m {
			r.count++
		}
		return out
	})
}

// replacePaths replaces each Unix path, keeping the character before it,
// which is not part of the path. A "//" straight after a colon is the
// rest of a URL ("https://..."), not a path.
func (r *redactor) replacePaths(s string) string {
	return unixPathPattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := unixPathPattern.FindStringSubmatch(m)
		if sub[1] == ":" && strings.HasPrefix(sub[2], "//") {
			return m
		}
		path := sub[2]
		trail := path[len(strings.TrimRight(path, ",;.:")):]
		r.count++
		return sub[1] + placeholderPath + trail
	})
}

// replaceName replaces every whole-word occurrence of re's name in s.
func (r *redactor) replaceName(s string, re *regexp.Regexp) string {
	var b strings.Builder
	i := 0
	for _, loc := range re.FindAllStringIndex(s, -1) {
		if !wordBoundary(s, loc[0], loc[1]) {
			continue
		}
		b.WriteString(s[i:loc[0]])
		b.WriteString(placeholderName)
		r.count++
		i = loc[1]
	}
	b.WriteString(s[i:])
	return b.String()
}

// wordBoundary reports whether s[start:end] is not glued to a letter or
// digit on either side.
func wordBoundary(s string, start, end int) bool {
	isWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	if start > 0 {
		before := []rune(s[:start])
		if isWord(before[len(before)-1]) {
			return false
		}
	}
	if end < len(s) {
		if isWord([]rune(s[end:])[0]) {
			return false
		}
	}
	return true
}

// NameCandidates returns the distinct words in texts worth looking up as
// chat or contact names: letters only, at least minNameLen long. There is
// no cap: a name dropped here would be posted as written, and the
// validated fields already bound how many words there can be. A caller
// looks each one up and passes the names found back in as Local.Names and
// Local.People.
func NameCandidates(texts ...string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, t := range texts {
		for _, w := range strings.FieldsFunc(t, func(r rune) bool { return !unicode.IsLetter(r) }) {
			key := strings.ToLower(w)
			if len([]rune(w)) < minNameLen || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, w)
		}
	}
	return out
}
