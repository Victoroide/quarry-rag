// Command testreport reads the JSON events of a `go test` invocation from
// standard input and reports on them. It writes a Markdown summary to
// standard output and package progress and failure diagnostics to standard
// error. The packages observed or named as arguments must all have a result.
//
// The command exits with status 1 when a package failed or did not build,
// when a package has no result, or when a result came from the test
// cache. The status of `go test` itself is not hidden: run the pipeline with
// pipefail so that either failure fails the step.
package main

import (
	"flag"
	"io"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	os.Exit(reportMain(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// reportMain runs the command with the given arguments and streams and returns
// its exit status. The process measurements in the tests run it, so that they
// cover the same steps as the command.
func reportMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	o, ok := parseOptions(args, stderr)
	if !ok {
		return 2
	}
	if o.spill {
		// A closed standard stream must reach the writer and spool cleanup.
		signal.Ignore(syscall.SIGPIPE)
	}
	return runReport(o, stdin, stdout, stderr, createDiagnosticSpool, spoolLimit)
}

func parseOptions(args []string, stderr io.Writer) (options, bool) {
	flags := flag.NewFlagSet("testreport", flag.ContinueOnError)
	flags.SetOutput(stderr)
	o := options{}
	flags.BoolVar(&o.spill, "diagnostic-spill", false, "bound JSONL input and spool test diagnostics to temporary storage")
	flags.IntVar(&o.slowest, "slowest", 10, "number of slowest tests to list per table (0 omits both tables)")
	flags.StringVar(&o.moduleCache, "module-cache", "", "state of the module cache, shown in the summary")
	flags.StringVar(&o.buildCache, "build-cache", "", "state of the build cache, shown in the summary")
	if err := flags.Parse(args); err != nil {
		return options{}, false
	}
	if o.slowest < 0 {
		printf(stderr, "testreport: slowest must be nonnegative\n")
		return options{}, false
	}
	o.expectedList = flags.Args()
	return o, true
}

func runReport(o options, in io.Reader, stdout, stderr io.Writer, factory spoolFactory, limit uint64) (status int) {
	r := newRun()
	diagnostics := &diagnosticWriter{Writer: stderr}
	decode := r.decode
	if o.spill {
		summary := &stickyWriter{Writer: stdout}
		delivery := &stickyWriter{Writer: stderr}
		stdout, diagnostics.Writer = summary, delivery
		r.store = newDiagnosticStore(factory)
		r.store.limit = limit
		defer func() {
			r.store.close()
			if r.store.failure != "" {
				diagnostics.startLine()
				printf(diagnostics, "testreport: diagnostic storage: %s\n", r.store.failure)
				status = 1
			}
			if summary.err != nil || delivery.err != nil {
				status = 1
			}
		}()
		r.names.names = make(map[string]string)
		decode = r.decodeSpill
	}
	err := decode(in, func(p *packageResult) { r.reportEnded(diagnostics, p) })
	r.resolveBuildFailures()
	r.writeFallbacks(diagnostics)
	if err != nil {
		diagnostics.startLine()
		printf(diagnostics, "%v\n", err)
		return 1
	}
	problems := r.problems(o.expectedList)
	r.summary(stdout, o, problems)
	for _, problem := range problems {
		diagnostics.startLine()
		printf(diagnostics, "testreport: %s\n", problem)
	}
	if len(problems) > 0 {
		return 1
	}
	return 0
}

// diagnosticWriter keeps reporter framing on its own line without changing
// the bytes between fragments in a compiler diagnostic.
type diagnosticWriter struct {
	io.Writer
	partialLine bool
}

func (w *diagnosticWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if n > 0 {
		w.partialLine = p[n-1] != '\n'
	}
	return n, err
}

func (w *diagnosticWriter) WriteString(s string) (int, error) {
	n, err := io.WriteString(w.Writer, s)
	if n > 0 {
		w.partialLine = s[n-1] != '\n'
	}
	return n, err
}

func (w *diagnosticWriter) failed() bool {
	delivery, ok := w.Writer.(*stickyWriter)
	return ok && delivery.err != nil
}

func (w *diagnosticWriter) startLine() {
	if w.partialLine {
		_, _ = w.WriteString("\n")
	}
}

// progress prints the package header and reports whether it printed a failure.
func progress(w *diagnosticWriter, p *packageResult) bool {
	if p.noTests {
		return false
	}
	w.startLine()
	switch p.outcome {
	case "pass", "skip":
		printf(w, "ok   \t%s\t%ss\n", p.name, seconds(p.elapsed))
		return false
	default:
		printf(w, "FAIL \t%s\t%ss\n", p.name, seconds(p.elapsed))
		return true
	}
}

// reportEnded prints the diagnostics of a package that just ended and then
// releases the output that only those diagnostics read.
func (r *run) reportEnded(w *diagnosticWriter, p *packageResult) {
	if !progress(w, p) {
		return
	}
	if p.failedBuild == "" {
		r.writeFailureDetails(w, p)
	} else if b := r.builds[p.failedBuild]; b != nil && b.failed {
		r.writeOutput(w, &b.output, &b.cursor)
	}
	r.releaseReported(p)
}

func (r *run) writeFallbacks(w *diagnosticWriter) {
	for _, name := range r.order {
		p := r.packages[name]
		if !p.reportable() || p.outcome != "" {
			continue
		}
		switch {
		case p.standaloneBuild != "":
			progress(w, p)
		case !p.didNotBuild():
			w.startLine()
			printf(w, "INCOMPLETE\t%s\n", p.name)
			r.writeFailureDetails(w, p)
		}
	}
	for _, id := range r.buildOrder {
		b := r.builds[id]
		name := buildPackage(id)
		standaloneVariant := b.failed && id != name && r.packages[name].standaloneBuild == id
		if b.hasPendingOutput() || r.independentBuilds[id] || standaloneVariant {
			w.startLine()
			printf(w, "BUILD FAIL\t%s\n", id)
			r.writeOutput(w, &b.output, &b.cursor)
		}
	}
}

func (b *buildResult) hasPendingOutput() bool {
	return (b.failed || b.referenced) && b.cursor.bytes < b.output.bytes()
}
