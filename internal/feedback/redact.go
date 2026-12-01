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
	// paths. A Unix path must start the text or follow a space, quote,
	// bracket or "=", so the "//" after "https:" and the "/" in "and/or"
	// are left alone.
	unixPathPattern    = regexp.MustCompile(`(^|[\s"'(\[=])((?:~|/)[^\s"'()\[\]<>]*/[^\s"'()\[\]<>]*)`)
	windowsPathPattern = regexp.MustCompile(`\b[A-Za-z]:\\[^\s"'<>]*`)
	// Phone numbers: a run of digits with the separators people write
	// them with. Whether a match is a phone number is decided by
	// isPhoneNumber, which counts digits and lets dates through.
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

// redactor removes private details from free text, counting what it
// removed so the preview can say so.
type redactor struct {
	names []string // longest first, so "Ann Lee" is replaced before "Ann"
	count int
}

func newRedactor(names []string) *redactor {
	seen := make(map[string]bool, len(names))
	kept := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		key := strings.ToLower(n)
		if len([]rune(n)) < minNameLen || seen[key] {
			continue
		}
		seen[key] = true
		kept = append(kept, n)
	}
	sort.Slice(kept, func(i, j int) bool { return len(kept[i]) > len(kept[j]) })
	return &redactor{names: kept}
}

// text returns s with every private detail replaced by its placeholder.
// The order matters: JIDs before emails (a JID is shaped like one), tokens
// before paths and phone numbers (a token may contain "/" or digit runs).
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
	s = r.replaceSubmatch(unixPathPattern, s, placeholderPath)
	s = r.replace(windowsPathPattern, s, placeholderPath)
	s = r.replaceFunc(phoneCandidatePattern, s, func(m string) string {
		if !isPhoneNumber(m) {
			return m
		}
		return placeholderPhone
	})
	for _, n := range r.names {
		s = r.replaceName(s, n)
	}
	return s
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

// replaceSubmatch replaces the second capture group of each match, keeping
// the first (the character before a path, which is not part of it).
func (r *redactor) replaceSubmatch(re *regexp.Regexp, s, placeholder string) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		sub := re.FindStringSubmatch(m)
		r.count++
		return sub[1] + placeholder
	})
}

// replaceName replaces every whole-word, case-insensitive occurrence of
// name in s.
func (r *redactor) replaceName(s, name string) string {
	lower := strings.ToLower(s)
	needle := strings.ToLower(name)
	var b strings.Builder
	i := 0
	for {
		j := strings.Index(lower[i:], needle)
		if j < 0 {
			break
		}
		start, end := i+j, i+j+len(needle)
		if wordBoundary(s, start, end) {
			b.WriteString(s[i:start])
			b.WriteString(placeholderName)
			r.count++
		} else {
			b.WriteString(s[i:end])
		}
		i = end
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

// isPhoneNumber decides whether a digit run is a phone number: at least
// seven digits, and not an ISO date (which also matches the run).
func isPhoneNumber(m string) bool {
	if isoDatePattern.MatchString(m) {
		return false
	}
	digits := 0
	for _, c := range m {
		if c >= '0' && c <= '9' {
			digits++
		}
	}
	return digits >= 7
}

// NameCandidates returns the distinct words in texts worth looking up as
// chat or contact names: letters only, at least minNameLen long, at most
// limit of them. A caller looks each one up and passes the full names
// found back in as Local.Names; redact then replaces only names that
// appear in the text in full.
func NameCandidates(limit int, texts ...string) []string {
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
			if len(out) == limit {
				return out
			}
		}
	}
	return out
}
