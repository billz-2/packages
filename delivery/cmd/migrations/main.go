// Command migrations writes the go-migrate files of the outbox and inbox tables into a service's migration
// directory, numbered after the last file there:
//
//	go run github.com/billz-2/packages/delivery/cmd/migrations@v0.2.0 -dir migrations/postgres
//
// It writes N_outbox.{up,down}.sql and N+1_processed_events.{up,down}.sql, rendered by outbox.Migration and
// inbox.Migration. It never overwrites a file, and refuses when the directory already creates one of the
// tables: a template change of a later version is a new migration written by hand (see the README).
// -skip-table-check lifts that refusal, for tables dropped or renamed since.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/billz-2/packages/delivery/inbox"
	"github.com/billz-2/packages/delivery/outbox"
)

const (
	module  = "github.com/billz-2/packages/delivery"
	command = module + "/cmd/migrations"

	defaultWidth = 6 // migrate create -seq -digits 6

	sideOutbox = "outbox"
	sideInbox  = "inbox"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

type config struct {
	dir                                  string
	outboxTable, failedTable, inboxTable string
	only                                 string
	dryRun, skipTableCheck               bool
}

type file struct {
	name    string
	content string
}

// run returns the exit code: 0 when the files are written (or would be, with -dry-run), 1 when it refuses
// or fails, 2 for a bad flag.
func run(args []string, stdout, stderr io.Writer) int {
	cfg, err := parseFlags(args, stderr)
	if err != nil {
		return 2 //nolint:mnd // the exit code of a usage error, as the flag package's
	}

	files, err := plan(cfg, version())
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "migrations:", err)

		return 1
	}

	if cfg.dryRun {
		for _, f := range files {
			_, _ = fmt.Fprintf(stdout, "would write %s:\n%s\n", filepath.Join(cfg.dir, f.name), f.content)
		}

		return 0
	}
	if err = write(cfg.dir, files); err != nil {
		_, _ = fmt.Fprintln(stderr, "migrations:", err)

		return 1
	}
	for _, f := range files {
		_, _ = fmt.Fprintln(stdout, "wrote", filepath.Join(cfg.dir, f.name))
	}
	_, _ = fmt.Fprintln(stdout, reminder(cfg))

	return 0
}

func parseFlags(args []string, stderr io.Writer) (config, error) {
	fs := flag.NewFlagSet("migrations", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cfg config
	fs.StringVar(&cfg.dir, "dir", "migrations/postgres", "the directory of the service's numbered migration files")
	fs.StringVar(&cfg.outboxTable, "outbox-table", "outbox", "the outbox table, as outbox.Options.Table")
	fs.StringVar(&cfg.failedTable, "failed-table", "outbox_failed",
		"the table of the records that can never be sent, as outbox.Options.FailedTable")
	fs.StringVar(&cfg.inboxTable, "inbox-table", "processed_events", "the inbox table, as inbox.Options.Table")
	fs.StringVar(&cfg.only, "only", "", "outbox or inbox: write the files of one side only")
	fs.BoolVar(&cfg.dryRun, "dry-run", false, "print the files instead of writing them")
	fs.BoolVar(&cfg.skipTableCheck, "skip-table-check", false,
		"write the files although an up migration of the directory creates one of the tables, for tables "+
			"dropped or renamed since; files are still never overwritten")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}

	if fs.NArg() > 0 {
		err := fmt.Errorf("unexpected arguments %q", fs.Args())
		_, _ = fmt.Fprintln(stderr, err)
		fs.Usage()

		return cfg, err
	}
	if cfg.only != "" && cfg.only != sideOutbox && cfg.only != sideInbox {
		err := fmt.Errorf("-only %q: want outbox or inbox", cfg.only)
		_, _ = fmt.Fprintln(stderr, err)

		return cfg, err
	}

	return cfg, nil
}

func (c config) outbox() bool { return c.only != sideInbox }

func (c config) inbox() bool { return c.only != sideOutbox }

// tables are the names the files create, for the check against the files already there.
func (c config) tables() []string {
	var names []string
	if c.outbox() {
		names = append(names, c.outboxTable, c.failedTable)
	}
	if c.inbox() {
		names = append(names, c.inboxTable)
	}

	return names
}

// plan renders the files and checks them against the directory; it writes nothing.
func plan(cfg config, ver string) ([]file, error) {
	info, err := os.Stat(cfg.dir)
	if err != nil {
		return nil, fmt.Errorf("the directory %s: %w", cfg.dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", cfg.dir)
	}

	tables := cfg.tables()
	for i, name := range tables {
		if slices.Contains(tables[:i], name) {
			return nil, fmt.Errorf("the table name %q is given twice", name)
		}
	}

	entries, err := os.ReadDir(cfg.dir)
	if err != nil {
		return nil, err
	}
	seq, err := next(entries)
	if err != nil {
		return nil, err
	}
	files, err := render(cfg, ver, seq)
	if err != nil {
		return nil, err
	}
	if !cfg.skipTableCheck {
		if err = refuseCreated(cfg.dir, entries, tables); err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		if _, statErr := os.Lstat(filepath.Join(cfg.dir, f.name)); !errors.Is(statErr, os.ErrNotExist) {
			return nil, fmt.Errorf("%s already exists: the command never overwrites a file",
				filepath.Join(cfg.dir, f.name))
		}
	}

	return files, nil
}

// numbered is a go-migrate file name: the version, an underscore, the title, up or down.
var numbered = regexp.MustCompile(`^([0-9]+)_.*\.(up|down)\.sql$`)

type sequence struct {
	n     uint64
	width int
}

// next is the number after the highest one of the directory, as wide as that one's prefix: the files sort
// by name as migrate orders them.
func next(entries []os.DirEntry) (sequence, error) {
	last := sequence{width: defaultWidth}
	for _, e := range entries {
		m := numbered.FindStringSubmatch(e.Name())
		if m == nil || e.IsDir() {
			continue
		}
		// migrate reads the version as a uint64 too
		n, err := strconv.ParseUint(m[1], 10, 64)
		if err != nil {
			return sequence{}, fmt.Errorf("%s: the version %s is not a migrate version: %w", e.Name(), m[1], err)
		}
		if n > last.n || (n == last.n && len(m[1]) > last.width) {
			last = sequence{n: n, width: len(m[1])}
		}
	}
	if last.n > math.MaxUint64-2 {
		return sequence{}, fmt.Errorf("the version %d leaves no room for two more", last.n)
	}

	return sequence{n: last.n + 1, width: last.width}, nil
}

func (s sequence) plus(k uint64) string {
	return fmt.Sprintf("%0*d", s.width, s.n+k)
}

func render(cfg config, ver string, seq sequence) ([]file, error) {
	var files []file
	if cfg.outbox() {
		up, down, err := outbox.Migration(outbox.Options{Table: cfg.outboxTable, FailedTable: cfg.failedTable})
		if err != nil {
			return nil, err
		}
		h := header(ver, flagsOf(cfg, sideOutbox))
		files = append(files, file{seq.plus(0) + "_outbox.up.sql", h + up},
			file{seq.plus(0) + "_outbox.down.sql", h + down})
	}
	if cfg.inbox() {
		up, down, err := inbox.Migration(inbox.Options{Table: cfg.inboxTable})
		if err != nil {
			return nil, err
		}
		k := uint64(0)
		if cfg.outbox() {
			k = 1
		}
		h := header(ver, flagsOf(cfg, sideInbox))
		files = append(files, file{seq.plus(k) + "_processed_events.up.sql", h + up},
			file{seq.plus(k) + "_processed_events.down.sql", h + down})
	}

	return files, nil
}

// flagsOf are the table flags that change a side's DDL, so that the header says how to render it again.
func flagsOf(cfg config, side string) string {
	var flags []string
	if side == sideOutbox {
		if cfg.outboxTable != "outbox" {
			flags = append(flags, "-outbox-table "+cfg.outboxTable)
		}
		if cfg.failedTable != "outbox_failed" {
			flags = append(flags, "-failed-table "+cfg.failedTable)
		}
	} else if cfg.inboxTable != "processed_events" {
		flags = append(flags, "-inbox-table "+cfg.inboxTable)
	}

	return strings.Join(flags, " ")
}

func header(ver, flags string) string {
	cmd := command
	if flags != "" {
		cmd += " " + flags
	}

	return "-- Generated by `go run " + cmd + "` from " + module + " " + ver + ".\n" +
		"-- Do not edit: an applied migration never changes; a change of the tables is a new migration.\n"
}

// version is the module version the command was built from: the main module under go run …@vX, a
// dependency under go run of a service that requires the module, "(devel)" in a checkout.
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "(devel)"
	}

	return moduleVersion(info)
}

func moduleVersion(info *debug.BuildInfo) string {
	mods := append([]*debug.Module{&info.Main}, info.Deps...)
	for _, m := range mods {
		if m.Path != module {
			continue
		}
		if m.Replace != nil {
			m = m.Replace
		}
		if m.Version != "" {
			return m.Version
		}
	}

	return "(devel)"
}

// createTable matches CREATE TABLE of a name, quoted or not, qualified by a schema (and a database) or not,
// IF NOT EXISTS or not. It reads code, as code returns it.
func createTable(name string) *regexp.Regexp {
	q := regexp.QuoteMeta(name)

	return regexp.MustCompile(`(?i)\bcreate\s+(?:(?:global\s+|local\s+)?(?:temp|temporary)\s+|unlogged\s+)?` +
		`table\s+(?:if\s+not\s+exists\s+)?(?:(?:"[^"]+"|[a-z_][a-z0-9_$]*)\s*\.\s*){0,2}(?:"` + q + `"|` + q +
		`(?:[^a-z0-9_$]|$))`)
}

// code blanks the comments and the string literals of a migration, so that commented-out DDL is not read as
// DDL and a "--" in a string does not hide the statement after it. Dollar-quoted bodies are kept: a DO block
// can create a table.
func code(sql string) string {
	out := []byte(sql)
	blank := func(from, to int) {
		for i := from; i < to; i++ {
			if out[i] != '\n' {
				out[i] = ' '
			}
		}
	}
	for i := 0; i < len(sql); {
		switch {
		case strings.HasPrefix(sql[i:], "--"):
			end := strings.IndexByte(sql[i:], '\n')
			if end < 0 {
				end = len(sql) - i
			}
			blank(i, i+end)
			i += end
		case strings.HasPrefix(sql[i:], "/*"):
			end := blockCommentEnd(sql, i)
			blank(i, end)
			i = end
		case sql[i] == '\'':
			end := quotedEnd(sql, i, i > 0 && (sql[i-1] == 'E' || sql[i-1] == 'e'))
			blank(i, end)
			i = end
		case sql[i] == '$' && dollarTag.MatchString(sql[i:]):
			tag := dollarTag.FindString(sql[i:])
			end := strings.Index(sql[i+len(tag):], tag)
			if end < 0 {
				return string(out)
			}
			i += len(tag) + end + len(tag)
		case sql[i] == '"':
			// a quoted identifier: kept, but a "--" in it is no comment
			end := strings.IndexByte(sql[i+1:], '"')
			if end < 0 {
				return string(out)
			}
			i += end + 2 //nolint:mnd // the two quotes
		default:
			i++
		}
	}

	return string(out)
}

var dollarTag = regexp.MustCompile(`^\$(?:[A-Za-z_][A-Za-z0-9_]*)?\$`)

// blockCommentEnd is the end of the comment at i; PostgreSQL nests block comments.
func blockCommentEnd(sql string, i int) int {
	depth := 0
	for i < len(sql) {
		switch {
		case strings.HasPrefix(sql[i:], "/*"):
			depth++
			i += 2
		case strings.HasPrefix(sql[i:], "*/"):
			depth--
			i += 2
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}

	return len(sql)
}

// quotedEnd is the end of the string literal at i: two quotes are a quote in it, and so is a backslash
// and a quote in an E-string.
func quotedEnd(sql string, i int, escapes bool) int {
	for j := i + 1; j < len(sql); j++ {
		switch {
		case escapes && sql[j] == '\\':
			j++
		case sql[j] == '\'' && j+1 < len(sql) && sql[j+1] == '\'':
			j++
		case sql[j] == '\'':
			return j + 1
		}
	}

	return len(sql)
}

// refuseCreated fails when an up migration of the directory already creates one of the tables: the command
// would add a second migration of the same table.
func refuseCreated(dir string, entries []os.DirEntry, tables []string) error {
	patterns := make([]*regexp.Regexp, len(tables))
	for i, name := range tables {
		patterns[i] = createTable(name)
	}

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".up.sql") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sql := code(string(content))
		for i, p := range patterns {
			if p.MatchString(sql) {
				return fmt.Errorf("%s already creates the table %s: the migrations are there. After an upgrade "+
					"that changes the tables, write the difference as a new migration by hand; if that table "+
					"was dropped or renamed since, run again with -skip-table-check", path, tables[i])
			}
		}
	}

	return nil
}

// write creates the files, none of which may exist, and removes those it wrote when one fails.
func write(dir string, files []file) error {
	var written []string
	for _, f := range files {
		path := filepath.Join(dir, f.name)
		err := writeNew(path, f.content)
		if err != nil {
			for _, p := range written {
				_ = os.Remove(p)
			}

			return err
		}
		written = append(written, path)
	}

	return nil
}

func writeNew(path, content string) error {
	//nolint:gosec // migration files are not secret; the service's repository keeps them
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err = f.WriteString(content); err != nil {
		_ = f.Close()
		_ = os.Remove(path)

		return err
	}

	return f.Close()
}

func reminder(cfg config) string {
	var parts []string
	if cfg.outbox() {
		parts = append(parts, fmt.Sprintf("outbox.New(db, outbox.Options{Table: %q, FailedTable: %q, …})",
			cfg.outboxTable, cfg.failedTable))
	}
	if cfg.inbox() {
		parts = append(parts, fmt.Sprintf("inbox.New(db, inbox.Options{Table: %q, …})", cfg.inboxTable))
	}

	return "Pass the same table names to " + strings.Join(parts, " and ") +
		"; the default names need no option. Commit the files; CD applies them before the pods start."
}
