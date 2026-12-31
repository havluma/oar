package oar

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Recall is a plain text search through what an agent wrote down (#151):
// the markdown files in some folders (a journal, a memory, notes) and their
// git history (what was changed or taken out, the commit messages). It
// gives short dated passages, the best first: "what did we decide about
// Prices?". Nothing heavy: the words of the question, rarer words counting
// more, and the newer first among equals.

// Passage is a piece of what was written.
type Passage struct {
	// Date is when it was written, as far as its text, heading, file name
	// or commit says (zero: unknown); Clock says whether Date has a time.
	Date  time.Time
	Clock bool
	// Where is the file (relative to its folder) and its heading, or the
	// commit.
	Where string
	Text  string
	words string // its text in lower case, for the search
	score float64
}

// RecallMax is how many passages Recall gives at most when asked for none.
const RecallMax = 8

// recallFileMax: larger files are not searched.
const recallFileMax = 4 << 20

// recallCommits is how many commits of each folder's history are searched.
const recallCommits = 400

// Recall searches dirs for query and gives the n best passages (0:
// RecallMax).
func Recall(ctx context.Context, query string, dirs []string, n int) ([]Passage, error) {
	terms := recallTerms(query)
	if len(terms) == 0 {
		return nil, errors.New("say what to recall in a few words")
	}
	if n <= 0 {
		n = RecallMax
	}
	var all []Passage
	for _, d := range dirs {
		all = append(all, filePassages(d)...)
		all = append(all, gitPassages(ctx, d)...)
	}
	// rarer words count more (idf)
	df := make([]int, len(terms))
	for i := range all {
		all[i].words = strings.ToLower(all[i].Text + " " + all[i].Where)
		for k, t := range terms {
			if strings.Contains(all[i].words, t) {
				df[k]++
			}
		}
	}
	var hits []Passage
	for _, p := range all {
		for k, t := range terms {
			if c := strings.Count(p.words, t); c > 0 {
				w := math.Log(1 + float64(len(all))/float64(df[k]))
				p.score += w * (1 + 0.2*math.Min(float64(c-1), 3))
			}
		}
		if p.score > 0 {
			hits = append(hits, p)
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if math.Abs(a.score-b.score) > 0.01 {
			return a.score > b.score
		}
		return a.Date.After(b.Date)
	})
	if len(hits) > n {
		hits = hits[:n]
	}
	return hits, nil
}

// recallStop are words of a question that say nothing about what is asked.
var recallStop = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`a an the and or but of to in on at by for with from about into over
		what which who whom whose when where why how did do does done we us our you your i me my it its is are was were be been
		this that these those there here any some all not no yes can could should would will shall may might
		has have had say said tell told find recall remember decide decided decision`) {
		recallStop[w] = true
	}
}

// recallTerms are the words of query to look for, cut to their stem (so
// "prices" finds "price" and "priced").
func recallTerms(query string) []string {
	var out []string
	seen := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !(r == '#' || r == '-' || r == '_' || r == '.' || r == '/' || isWordRune(r))
	}) {
		w = strings.Trim(w, "-_./")
		if w == "" || recallStop[w] || (len([]rune(w)) < 3 && !isNumber(w)) {
			continue
		}
		w = stem(w)
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}

func isWordRune(r rune) bool {
	return r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r > 127
}

func isNumber(w string) bool {
	_, err := strconv.Atoi(strings.TrimPrefix(w, "#"))
	return err == nil
}

// stem takes a common English ending off a long enough word.
func stem(w string) string {
	for _, end := range []string{"ing", "ies", "ed", "es", "s"} {
		if strings.HasSuffix(w, end) && len(w)-len(end) >= 4 {
			return strings.TrimSuffix(w, end)
		}
	}
	return w
}

// filePassages are the passages of the markdown files in dir (not in
// hidden folders).
func filePassages(dir string) []Passage {
	var out []Passage
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != dir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(filepath.Ext(p), ".md") {
			return nil
		}
		if fi, err := d.Info(); err != nil || fi.Size() > recallFileMax {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		mod := time.Time{}
		if fi, err := d.Info(); err == nil {
			mod = fi.ModTime()
		}
		out = append(out, passagesOf(filepath.ToSlash(rel), string(b), mod)...)
		return nil
	})
	return out
}

var (
	isoDate   = regexp.MustCompile(`\b(20\d\d)-(\d\d)-(\d\d)\b`)
	dayMonth  = regexp.MustCompile(`(?i)\b(\d{1,2}) (jan|feb|mar|apr|may|jun|jul|aug|sep|sept|oct|nov|dec|january|february|march|april|june|july|august|september|october|november|december)\b(?: (20\d\d))?`)
	clockLine = regexp.MustCompile(`^[-*] (\d\d):(\d\d)\b`)
	listItem  = regexp.MustCompile(`^(?:[-*+] |\d+[.)] )`)
)

var months = map[string]time.Month{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}

// dateIn is the first date written in s (year: from year when the text
// gives none).
func dateIn(s string, year int) (time.Time, bool) {
	if m := isoDate.FindStringSubmatch(s); m != nil {
		if t, err := time.ParseInLocation("2006-01-02", m[0], time.Local); err == nil {
			return t, true
		}
	}
	if m := dayMonth.FindStringSubmatch(s); m != nil && year > 0 {
		d, _ := strconv.Atoi(m[1])
		y := year
		if m[3] != "" {
			y, _ = strconv.Atoi(m[3])
		}
		if d >= 1 && d <= 31 {
			return time.Date(y, months[strings.ToLower(m[2])[:3]], d, 0, 0, 0, 0, time.Local), true
		}
	}
	return time.Time{}, false
}

// passagesOf splits a markdown file into passages: each list item (with
// the lines that go on from it) and each paragraph, under its heading.
// A passage's date is the one its text names, else its heading's, else
// the file name's (a journal's day; its "- 09:12" items have the time).
func passagesOf(rel, text string, mod time.Time) []Passage {
	year := mod.Year()
	fileDate, fileDated := dateIn(filepath.Base(rel), year)
	if fileDated {
		year = fileDate.Year()
	}
	var out []Passage
	heading := ""
	headDate, headDated := time.Time{}, false
	var cur []string
	flush := func() {
		body := strings.TrimSpace(strings.Join(cur, " "))
		cur = nil
		if body == "" {
			return
		}
		p := Passage{Where: rel, Text: body}
		if heading != "" {
			p.Where += " (" + heading + ")"
		}
		switch {
		case fileDated && clockLine.MatchString(body):
			m := clockLine.FindStringSubmatch(body)
			h, _ := strconv.Atoi(m[1])
			mi, _ := strconv.Atoi(m[2])
			p.Date, p.Clock = fileDate.Add(time.Duration(h)*time.Hour+time.Duration(mi)*time.Minute), true
		default:
			if t, ok := dateIn(body, year); ok {
				p.Date = t
			} else if headDated {
				p.Date = headDate
			} else if fileDated {
				p.Date = fileDate
			}
		}
		out = append(out, p)
	}
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(l)
		switch {
		case t == "":
			flush()
		case strings.HasPrefix(t, "#"):
			flush()
			heading = strings.TrimSpace(strings.TrimLeft(t, "#"))
			headDate, headDated = dateIn(heading, year)
		case listItem.MatchString(l): // an item at the margin starts a passage
			flush()
			cur = append(cur, t)
		default:
			cur = append(cur, t)
		}
	}
	flush()
	return out
}

// gitPassages are what dir's history holds that its files may not any
// more: the lines its commits took out or changed, and its commit messages.
func gitPassages(ctx context.Context, dir string) []Passage {
	if !exists(filepath.Join(dir, ".git")) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "git", "-C", dir, "log", "-n", strconv.Itoa(recallCommits), "-p", "--unified=0", "--no-color", "--no-ext-diff",
		"--date=iso-strict", "--format=%x00%h %ad %s", "--", "*.md")
	c.WaitDelay = 2 * time.Second // a child git started does not hold the call past its timeout
	out, err := c.Output()
	if err != nil {
		return nil
	}
	var ps []Passage
	var sha, file string
	var when time.Time
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	sc.Buffer(make([]byte, 1<<16), 1<<22)
	for sc.Scan() {
		l := sc.Text()
		switch {
		case strings.HasPrefix(l, "\x00"):
			f := strings.SplitN(strings.TrimPrefix(l, "\x00"), " ", 3)
			if len(f) < 3 {
				continue
			}
			sha, file = f[0], ""
			when, _ = time.Parse(time.RFC3339, f[1])
			ps = append(ps, Passage{Date: when, Clock: true, Where: "git " + sha + " message", Text: f[2]})
		case strings.HasPrefix(l, "+++ "):
			file = strings.TrimPrefix(strings.TrimPrefix(l, "+++ "), "b/")
		case strings.HasPrefix(l, "--- "):
			if file == "" || strings.HasPrefix(l, "--- a/") {
				file = strings.TrimPrefix(strings.TrimPrefix(l, "--- "), "a/")
			}
		case strings.HasPrefix(l, "-") && sha != "":
			t := strings.TrimSpace(strings.TrimPrefix(l, "-"))
			if len(t) < 12 { // a bare bullet, a rule
				continue
			}
			ps = append(ps, Passage{Date: when, Clock: true, Where: "git " + sha + ", an earlier line of " + file, Text: t})
		}
	}
	return ps
}

// FormatPassages writes passages the way the recall tool gives them: one per
// paragraph, dated, its text cut to about width characters.
func FormatPassages(ps []Passage, width int) string {
	if len(ps) == 0 {
		return "Nothing found."
	}
	var b strings.Builder
	for i, p := range ps {
		if i > 0 {
			b.WriteString("\n\n")
		}
		date := "undated"
		if !p.Date.IsZero() {
			date = p.Date.Format("2006-01-02")
			if p.Clock {
				date = p.Date.Format("2006-01-02 15:04")
			}
		}
		text := p.Text
		if r := []rune(text); width > 0 && len(r) > width {
			text = string(r[:width]) + " …"
		}
		fmt.Fprintf(&b, "%s · %s\n%s", date, p.Where, text)
	}
	return b.String()
}

// RecallTool is the recall tool over dirs.
func RecallTool(dirs ...string) Tool {
	return Tool{
		Def: ToolDef{Name: "recall", Description: "Search what you wrote down (journal, memory, your own notes) and its git history (lines changed or taken out, commit messages) for a few words, e.g. \"decision prices\" or \"Ledgerford storefront\". Gives short dated passages, the best first. Plain word search: use the words the passage would use.",
			InputSchema: schema(`{"type":"object","properties":{"query":{"type":"string","description":"the words to look for"},"limit":{"type":"number","description":"passages at most (default 8, at most 30)"}},"required":["query"]}`)},
		Run: func(ctx context.Context, input json.RawMessage) (string, error) {
			var in struct {
				Query string
				Limit int
			}
			if err := decode(input, &in); err != nil {
				return "", err
			}
			ps, err := Recall(ctx, in.Query, dirs, min(in.Limit, 30))
			if err != nil {
				return "", err
			}
			return FormatPassages(ps, 400), nil
		},
	}
}
