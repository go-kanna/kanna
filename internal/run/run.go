// Package run runs a plan, one task after the other, and says what happened to
// the working tree.
//
// What a run changed is read from the tree, around each task, rather than from
// what the generator says: it is then right for a generator that fails halfway
// too. Nothing is undone when a task fails, as what completed is sound.
package run

import (
	"context"
	"fmt"
	"go/build"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/go-kanna/internal/deps"

	"github.com/go-kanna/kanna/internal/module"
	"github.com/go-kanna/kanna/internal/plan"
)

// The exit codes of a run.
const (
	ExitOK      = 0
	ExitFailure = 1 // a task failed, differs, or was not run
)

// Config says how to run a plan.
type Config struct {
	// Build is the build context the directives run with.
	Build build.Context

	// Check compares what is on disk with what would be generated, writing
	// nothing.
	Check bool

	// Tags holds the comma-separated build tags the generators load their
	// packages with.
	Tags string

	// Out receives the report, and Err what the generators print, below the
	// task that printed it.
	Out, Err io.Writer

	// Dir is where kanna gen runs, which the generators write the paths of
	// what they report from.
	Dir string
}

// state is how a task ended up.
type state int

const (
	done state = iota
	failed
	skipped
)

// result is what became of a task.
type result struct {
	task    *plan.Task
	state   state
	changes []change
	output  string

	// after holds the failed tasks a skipped one comes after.
	after []*plan.Task
}

// change is a file a task changed.
type change struct {
	path   string
	action string
}

// Run runs p, which has to be free of Problems, and returns the code to exit
// with.
//
// A task that fails stops only what comes after it, through any tasks between,
// as go build does a package: the rest still runs, and the report tells every
// failure at once.
func Run(ctx context.Context, p *plan.Plan, cfg Config) int {
	results := runAll(ctx, p, cfg)
	ok := !slices.ContainsFunc(results, func(r result) bool { return r.state != done })
	switch {
	case cfg.Check && ok:
		fmt.Fprintf(cfg.Out, "%s up to date\n", count(len(p.Tasks), "task"))
	case cfg.Check:
		reportCheckFailure(cfg, p.Module, results)
	case ok:
		reportSuccess(cfg, p.Module, results)
	default:
		reportFailure(cfg, p.Module, results)
	}
	if !ok {
		return ExitFailure
	}
	return ExitOK
}

// runAll runs the tasks of p in order, leaving out each that comes after one
// that failed: what it would read is not what a run would give it, and a check
// of it would compare with what no run gives.
func runAll(ctx context.Context, p *plan.Plan, cfg Config) []result {
	results := make([]result, 0, len(p.Tasks))
	ended := make(map[*plan.Task]result, len(p.Tasks))
	checked := checkTogether(ctx, p, cfg)
	for _, t := range p.Tasks {
		if blocked := failedBefore(t, ended, p.Tasks); len(blocked) > 0 || ctx.Err() != nil {
			r := result{task: t, state: skipped, after: blocked}
			ended[t] = r
			results = append(results, r)
			continue
		}
		if o, ok := checked[t]; ok {
			r := result{task: t, output: o.Stdout + o.Stderr}
			ended[t] = r
			results = append(results, r)
			continue
		}

		var before map[string]fs.FileInfo
		if !cfg.Check {
			before = snapshot(p.Module)
		}
		output, err := runTask(ctx, t, cfg)
		r := result{task: t, output: output}
		if !cfg.Check {
			r.changes = diff(p.Module, before, snapshot(p.Module))
		}
		if err != nil {
			r.state, r.output = failed, withCause(output, err)
		}
		ended[t] = r
		results = append(results, r)
	}
	return results
}

// checkTogether checks the tasks of p with one process for each tool, and returns
// how those ended that are up to date. Only a check can be done so: a task that
// writes changes what the next one reads.
func checkTogether(ctx context.Context, p *plan.Plan, cfg Config) map[*plan.Task]deps.Outcome {
	checked := make(map[*plan.Task]deps.Outcome)
	if !cfg.Check {
		return checked
	}
	// What is pending is told in the environment, which a batch has one of.
	tasks := slices.DeleteFunc(slices.Clone(p.Tasks), func(t *plan.Task) bool { return len(t.Pending) > 0 })
	for _, ofTool := range plan.ByTool(tasks) {
		maps.Copy(checked, plan.Batch(ctx, cfg.Build, ofTool, plan.TagsFlag(cfg.Tags), environ(cfg, "")...))
	}
	return checked
}

func environ(cfg Config, pending string) []string {
	check := ""
	if cfg.Check {
		check = "1"
	}
	return []string{deps.PendingEnv + "=" + pending, "KANNA_CHECK=" + check, deps.DirEnv + "=" + cfg.Dir}
}

// failedBefore returns the failed tasks t comes after, through any left out
// between, in the order they ran.
func failedBefore(t *plan.Task, ended map[*plan.Task]result, order []*plan.Task) []*plan.Task {
	failedOnes := make(map[*plan.Task]bool)
	for _, e := range t.After {
		r := ended[e.From]
		switch r.state {
		case failed:
			failedOnes[e.From] = true
		case skipped:
			for _, f := range r.after {
				failedOnes[f] = true
			}
		case done:
		}
	}
	return slices.DeleteFunc(slices.Clone(order), func(o *plan.Task) bool { return !failedOnes[o] })
}

// withCause returns what a failed task printed, or why it could not run.
func withCause(output string, err error) string {
	if strings.TrimSpace(output) != "" {
		return output
	}
	return err.Error() + "\n"
}

// runTask runs t and returns what it printed.
func runTask(ctx context.Context, t *plan.Task, cfg Config) (string, error) {
	d := t.At[0]
	cmd := d.Command(ctx, cfg.Build, t.Words(plan.TagsFlag(cfg.Tags)...))

	pending, err := pendingFile(t)
	if err != nil {
		return "", err
	}
	if pending != "" {
		defer os.Remove(pending) //nolint:errcheck // a file in the temporary directory
	}
	cmd.Env = append(cmd.Env, environ(cfg, pending)...)

	output, err := cmd.CombinedOutput()
	return string(output), err
}

// pendingFile writes what t is to take as coming into a file for it, and
// returns its path, or "" when there is nothing to take so.
func pendingFile(t *plan.Task) (string, error) {
	if len(t.Pending) == 0 {
		return "", nil
	}
	f, err := os.CreateTemp("", "kanna-pending-")
	if err != nil {
		return "", fmt.Errorf("write what is pending: %w", err)
	}
	_, err = f.WriteString(strings.Join(t.Pending, "\n") + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("write what is pending: %w", err)
	}
	return f.Name(), nil
}

// snapshot returns the Go files of m, as they stand. A generator replaces a file
// by renaming a new one over it, so what is read here tells any change apart.
func snapshot(m *module.Module) map[string]fs.FileInfo {
	files := make(map[string]fs.FileInfo)
	// A file that goes while this walks is a file not listed.
	_ = module.Walk(m.Dir, func(file string) error {
		if info, err := os.Lstat(file); err == nil {
			files[file] = info
		}
		return nil
	})
	return files
}

// diff returns how after differs from before, sorted by path.
func diff(m *module.Module, before, after map[string]fs.FileInfo) []change {
	var changes []change
	for _, path := range slices.Sorted(maps.Keys(after)) {
		was, ok := before[path]
		is := after[path]
		if !ok || !os.SameFile(was, is) || was.Size() != is.Size() || !was.ModTime().Equal(is.ModTime()) {
			changes = append(changes, change{path: m.Rel(path), action: "wrote"})
		}
	}
	for _, path := range slices.Sorted(maps.Keys(before)) {
		if _, ok := after[path]; !ok {
			changes = append(changes, change{path: m.Rel(path), action: "removed"})
		}
	}
	slices.SortFunc(changes, func(a, b change) int { return strings.Compare(a.path, b.path) })
	return changes
}

// reportSuccess reports a run that went through, in one line when there is
// nothing to tell.
func reportSuccess(cfg Config, m *module.Module, results []result) {
	changed := changedFiles(results)
	quiet := changed == 0 && !slices.ContainsFunc(results, func(r result) bool {
		return strings.TrimSpace(r.output) != ""
	})
	if !quiet {
		rows := newTable(m, results)
		for _, r := range results {
			rows.write(cfg, "", r)
		}
	}
	fmt.Fprintf(cfg.Out, "%s, %s changed\n", count(len(results), "task"), count(changed, "file"))
}

// reportFailure reports a run that a task stopped.
func reportFailure(cfg Config, m *module.Module, results []result) {
	w := cfg.Out
	rows := newTable(m, results)
	counts := make(map[state]int)
	for _, r := range results {
		rows.write(cfg, []string{done: "completed", failed: "failed", skipped: "not run"}[r.state], r)
		counts[r.state]++
	}
	fmt.Fprintf(w, "\n%d completed, %d failed, %d not run\n", counts[done], counts[failed], counts[skipped])

	note := ""
	if changed := changedFiles(results); changed > 0 {
		note = "; completed changes remain in the working tree"
		if counts[done] == 0 {
			note = "; what it wrote remains in the working tree"
		}
	}
	fmt.Fprintf(w, "%s changed%s\n", count(changedFiles(results), "file"), note)
}

// reportCheckFailure reports a check that did not come out clean.
func reportCheckFailure(cfg Config, m *module.Module, results []result) {
	rows := newTable(m, results)
	counts := make(map[state]int)
	for _, r := range results {
		rows.write(cfg, []string{done: "up to date", failed: "failed", skipped: "not checked"}[r.state], r)
		counts[r.state]++
	}
	fmt.Fprintf(cfg.Out, "\n%d up to date, %d failed, %d not checked\n", counts[done], counts[failed], counts[skipped])
}

func changedFiles(results []result) int {
	files := make(map[string]bool)
	for _, r := range results {
		for _, c := range r.changes {
			files[c.path] = true
		}
	}
	return len(files)
}

// count says n of what noun names, as "1 file" or "3 files".
func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// table lays results out in columns.
type table struct {
	m                  *module.Module
	state, place, tool int
}

func newTable(m *module.Module, results []result) table {
	tb := table{m: m, state: len("not checked")}
	for _, r := range results {
		tb.place = max(tb.place, len(tb.placeOf(r.task)))
		tb.tool = max(tb.tool, len(r.task.Tool))
	}
	return tb
}

func (tb table) placeOf(t *plan.Task) string {
	return fmt.Sprintf("%s:%d", tb.m.Rel(t.At[0].File), t.At[0].Line)
}

// write writes the lines of r, starting with its label, to the report, and
// what its generator printed to cfg.Err, indented below it. A run that went
// through has no labels, and is indented in place of them.
func (tb table) write(cfg Config, label string, r result) {
	w := cfg.Out
	start := "  "
	if label != "" {
		start = fmt.Sprintf("%-*s  ", tb.state, label)
	}
	head := fmt.Sprintf("%s%-*s  %-*s", start, tb.place, tb.placeOf(r.task), tb.tool, r.task.Tool)

	outcomes := make([]string, 0, len(r.changes))
	for _, c := range r.changes {
		outcomes = append(outcomes, c.action+" "+c.path)
	}
	if len(outcomes) == 0 && r.state == done && label == "" {
		outcomes = []string{"unchanged"}
	}
	if len(r.after) > 0 {
		places := make([]string, 0, len(r.after))
		for _, t := range r.after {
			places = append(places, tb.placeOf(t))
		}
		outcomes = append(outcomes, "after failed "+strings.Join(places, ", "))
	}
	if len(outcomes) == 0 {
		fmt.Fprintln(w, strings.TrimRight(head, " "))
	} else {
		fmt.Fprintf(w, "%s  %s\n", head, outcomes[0])
		for _, o := range outcomes[1:] {
			fmt.Fprintf(w, "%*s%s\n", len(head)+2, "", o)
		}
	}
	for line := range strings.Lines(strings.TrimSpace(r.output)) {
		fmt.Fprintf(cfg.Err, "  %s", line)
		if !strings.HasSuffix(line, "\n") {
			fmt.Fprintln(cfg.Err)
		}
	}
}
