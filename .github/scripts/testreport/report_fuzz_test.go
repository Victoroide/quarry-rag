package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func FuzzCacheResultFragments(f *testing.F) {
	const pkg = "probe"
	const marker = "ok  \t" + pkg + "\t(cached)"
	longName := strings.Repeat("é", 4096)
	f.Add(pkg, marker+"\nok  \tprobe\t0.000s\n", []byte{0}, uint16(7))
	f.Add(pkg, marker+"\r\n", []byte{1, 2}, uint16(1))
	f.Add(pkg, marker+"\tcoverage: 24.6% of statements [no tests to run]\n", []byte{}, uint16(9))
	f.Add(pkg, marker+"\tcoverage: [no statements] [no fuzz tests to fuzz]\n", []byte{2}, uint16(4))
	f.Add(pkg, marker+"\tcoverage: 100.0% of statements in "+strings.Repeat("example.test/path/...,", 128)+"./... [no tests to run]\r\n", []byte{}, uint16(7))
	f.Add(pkg, marker+"\tcoverage: \n", []byte{}, uint16(2))
	f.Add(pkg, marker+"\tcoverage: instrument initialized\n", []byte{}, uint16(7))
	f.Add(pkg, marker+" coverage: arbitrary trailing text\n", []byte{}, uint16(7))
	f.Add(pkg, "before\n"+marker+"\n", []byte{3, 0, 4, 5, 6, 7, 8, 9}, uint16(2))
	f.Add(pkg, marker+"\n"+marker, []byte{7, 0, 8}, uint16(1))
	f.Add(longName, "ok  \t"+longName+"x\t(cached)\nok  \t"+longName+"\t(cached)\n", []byte{1}, uint16(1023))
	f.Add("bad\tname", "ok  \tbad\tname\t(cached)\n", []byte{}, uint16(3))
	f.Add("bad\rname", "ok  \tbad\rname\t(cached)\n", []byte{}, uint16(3))
	f.Add("bad\nname", "ok  \tbad\nname\t(cached)\n", []byte{}, uint16(3))
	f.Add("", "ok  \t\t(cached)\n", []byte{}, uint16(4))

	suffix := regexp.MustCompile(`^(\tcoverage: [^\n]*| \[no tests to run\]| \[no fuzz tests to fuzz\]|\[-fuzz matches more than one fuzz test, won't fuzz\])?$`)
	f.Fuzz(func(t *testing.T, name, output string, operations []byte, fragmentSize uint16) {
		if len(name) > 8*1024 || len(output) > 64*1024 || len(operations) > 256 {
			t.Skip("input exceeds size limits")
		}
		var events []event
		const maxFragments = 4096
		width := max(1, int(fragmentSize), (len(output)+maxFragments-1)/maxFragments)
		for offset := 0; offset < len(output); offset += width {
			fragment := output[offset:min(offset+width, len(output))]
			events = append(events, event{Action: "output", Package: name, Output: fragment})
			if offset/width >= len(operations) {
				continue
			}
			switch operations[offset/width] % 10 {
			case 1:
				events = append(events, event{Action: "build-output", ImportPath: name, Output: fragment})
			case 2:
				other := name + "/other"
				events = append(events, event{Action: "output", Package: other, Output: fragment})
			case 3:
				events = append(events, event{Action: "output", Package: name, Test: "TestP", Output: fragment})
			case 4:
				events = append(events, event{Action: "output", Package: name, OutputType: "frame", Output: fragment})
			case 5:
				events = append(events, event{Action: "start", Package: name})
			case 6:
				events = append(events, event{Action: "pass", Package: name, Test: "TestP"})
			case 7:
				events = append(events, event{Action: "pass", Package: name})
			case 8:
				events = append(events, event{Action: "skip", Package: name})
			case 9:
				events = append(events, event{Action: "fail", Package: name})
			}
		}
		events = append(events, event{Action: "pass", Package: name})

		r := newRun()
		var batch bytes.Buffer
		for _, ev := range events {
			result := r.add(ev)
			switch {
			case name == "" || ev.Package != name:
				continue
			case ev.Action == "output" && ev.Test == "" && ev.OutputType == "":
				batch.WriteString(ev.Output)
				continue
			case ev.Test == "" && (ev.Action == "pass" || ev.Action == "skip" || ev.Action == "fail"):
				lines := strings.Split(batch.String(), "\n")
				want := false
				if ev.Action == "pass" && len(lines) > 1 && lines[len(lines)-1] == "" && !strings.ContainsAny(name, "\t\r\n") {
					line := strings.TrimSuffix(lines[len(lines)-2], "\r")
					rest, matches := strings.CutPrefix(line, "ok  \t"+name+"\t(cached)")
					want = matches && suffix.MatchString(rest)
				}
				if result == nil || result.cached != want {
					t.Fatalf("terminal %s for %q on %q in %d-byte fragments, want cached = %t", ev.Action, name, batch.Bytes(), width, want)
				}
			}
			batch.Reset()
		}
	})
}

func FuzzDecodeTestReportEvents(f *testing.F) {
	f.Add(fixture(f, "timeout.json"))
	f.Add(`{"Action":"start","Package":"a"}{"Action":"output","Package":"a","Test":"TestFault","Output":"partial"}{`)
	f.Add(`{"Action":"run","Package":"a","Test":"TestA"}{"Action":"run","Package":"b","Test":"TestB"}{"Action":"pass","Package":"a"}`)
	f.Add(strings.Repeat(`{"Action":"run","Package":"a","Test":"TestRepeated"}`, 129))
	sharedBuild := fixture(f, "shared-build.json")
	f.Add(sharedBuild)
	f.Add(sharedBuild + `{"Action":"build-output"`)
	collision := []event{
		{Action: "start", Package: "p"},
		{Action: "run", Package: "p", Test: "TestP"},
		{Action: "output", Package: "p", Test: "TestP", Output: "unfinished test output\n"},
		{Action: "build-output", ImportPath: "p [p.test]", Output: "compiler diagnostic\n"},
		{Action: "build-fail", ImportPath: "p [p.test]"},
	}
	f.Add(stream(f, collision...))
	f.Add(stream(f, append(collision, event{Action: "fail", Package: "q", FailedBuild: "p [p.test]"})...))
	f.Add(`{"Action":"fail","Package":"a","FailedBuild":"dep [dep.test]"}` +
		`{"Action":"build-output","ImportPath":"dep [dep.test]","Output":"compiler diagnostic"}`)
	marker := event{Action: "output", Package: "a", Output: "?   \ta\t[no test files]\n"}
	f.Add(stream(f, marker, event{Action: "fail", Package: "a"}))
	f.Add(stream(f, marker))
	f.Add(stream(f, marker,
		event{Action: "output", Package: "b", Output: marker.Output},
		event{Action: "skip", Package: "b"},
		event{Action: "skip", Package: "a"}))
	f.Add(stream(f, event{Action: "output", Package: "a", Output: marker.Output[:9]},
		event{Action: "output", Package: "a", Output: marker.Output[9:]},
		event{Action: "bench", Package: "a", Test: "BenchmarkProbe"},
		event{Action: "skip", Package: "a"}))
	f.Add("")

	omission := regexp.MustCompile(`^--- INCOMPLETE OUTPUT OMITTED: \d+ bytes, \d+ tests$`)
	fragment := regexp.MustCompile(`<build-fragment:\d+>`)
	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > 64*1024 {
			t.Skip("input exceeds 64 KiB")
		}
		code, stdout, stderr := report(t, input)
		if code != 0 && code != 1 {
			t.Fatalf("exit status = %d, want 0 or 1", code)
		}
		if !utf8.ValidString(stdout) || !utf8.ValidString(stderr) {
			t.Fatal("report is invalid UTF-8")
		}
		if stdout == "" {
			if code != 1 || !strings.Contains(stderr, "read go test events:") {
				t.Fatalf("empty summary without a decode error, exit %d", code)
			}
		} else if !strings.HasPrefix(stdout, "## Race tests\n") {
			t.Fatal("invalid summary heading")
		}

		// Clear user-controlled strings before checking generated markers.
		var events []event
		var tail string
		eventStream := json.NewDecoder(strings.NewReader(input))
		for {
			var ev event
			if err := eventStream.Decode(&ev); err != nil {
				if stdout == "" {
					tail = "{"
				}
				break
			}
			switch {
			case ev.Action == "build-output":
				ev.Output = fmt.Sprintf("<build-fragment:%d>\n", len(events))
			case ev.Output != "":
				ev.Output = "sanitized output\n"
			}
			if ev.Test != "" {
				ev.Test = fmt.Sprintf("Test%x", ev.Test)
			}
			ev.Package = fmt.Sprintf("%x", ev.Package)
			ev.ImportPath = fmt.Sprintf("%x", ev.ImportPath)
			ev.FailedBuild = fmt.Sprintf("%x", ev.FailedBuild)
			events = append(events, ev)
		}
		_, _, sanitized := report(t, stream(t, events...)+tail)
		seen := map[string]bool{}
		for _, match := range fragment.FindAllString(sanitized, -1) {
			if seen[match] {
				t.Fatalf("build output fragment %q was emitted twice", match)
			}
			seen[match] = true
		}
		for line := range strings.SplitSeq(sanitized, "\n") {
			if strings.HasPrefix(line, "--- INCOMPLETE OUTPUT OMITTED:") && !omission.MatchString(line) {
				t.Fatalf("invalid omission marker %q", line)
			}
		}
	})
}

func FuzzIncompletePackageBuildCollision(f *testing.F) {
	f.Add(uint8(1), uint8(7), true, true, false)
	f.Add(uint8(2), uint8(2), false, false, false)
	f.Add(uint8(0), uint8(1), false, true, true)
	f.Fuzz(func(t *testing.T, variant, fragmentSize uint8, buildFirst, referenced, malformed bool) {
		const detail = "<compiler:first><compiler:last>\r\n"
		id := "p"
		if variant != 0 {
			id = fmt.Sprintf("p [probe%d.test]", variant)
		}
		activity := []event{
			{Action: "start", Package: "p"},
			{Action: "output", Package: "p", Test: "TestP", Output: "<test:unfinished>\n"},
		}
		var build []event
		width := max(1, int(fragmentSize))
		for i := 0; i < len(detail); i += width {
			build = append(build, event{Action: "build-output", ImportPath: id, Output: detail[i:min(i+width, len(detail))]})
		}
		build = append(build, event{Action: "build-fail", ImportPath: id})
		var terminal []event
		buildRow := id
		buildHeader := "BUILD FAIL\t" + id + "\n"
		if referenced {
			terminal = append(terminal, event{Action: "fail", Package: "q", FailedBuild: id})
			buildRow = "q"
			if buildFirst {
				buildHeader = "FAIL \tq\t0.00s\n"
			}
		}
		events := slices.Concat(activity, terminal, build)
		if buildFirst {
			events = slices.Concat(build, terminal, activity)
		}
		input := stream(t, events...)
		if malformed {
			input += "{"
		}
		code, stdout, stderr := report(t, input, "p")
		if code != 1 {
			t.Fatalf("exit status = %d, want 1", code)
		}
		requireOnce(t, stderr, "INCOMPLETE\tp\n--- INCOMPLETE: TestP\n<test:unfinished>\n",
			buildHeader+detail, "<compiler:first>", "<compiler:last>")
		requireAbsent(t, stderr, "FAIL \tp\t")
		if malformed {
			if stdout != "" || !strings.HasSuffix(stderr, "read go test events: unexpected EOF\n") {
				t.Fatalf("malformed stream summary = %q, diagnostics = %q", stdout, stderr)
			}
			return
		}
		requireOnce(t, stdout, "| 0 | 0 | 1 | 0 | 1 |", "| p | no result | 0.00 |", "- p has no result\n",
			"| "+tableCell(buildRow)+" | did not build | 0.00 |", "- "+tableCell(buildRow)+" did not build\n")
		requireOnce(t, stderr, "testreport: p has no result\n", "testreport: "+buildRow+" did not build\n")
		if referenced {
			requireAbsent(t, stdout, "| "+tableCell(id)+" | did not build |", "- "+tableCell(id)+" did not build\n")
		}
	})
}

func FuzzNoTestResultLine(f *testing.F) {
	const line = "?   \tprobe\t[no test files]"
	for _, output := range []string{
		line + "\n", line + "\r\n", "?   \tother\t[no test files]\n",
		"diagnostic: " + line + "\n", line + " extra\n", line, line + "\r",
		"?  \tprobe\t[no test files]\n", line + " \n", line + "\n\n", line + "\r\r\n",
		"other line\n" + line + "\n", line + "\nother line\n", "[no test files]\n", "?   \tprobe\t",
		line + "\xff\n",
	} {
		f.Add("probe", output, uint16(64))
		f.Add("probe", output, uint16(1))
	}
	for _, name := range []string{"", "pro\tbe", "pro\rbe", "pro\nbe", "pro\xffbe"} {
		f.Add(name, "?   \t"+name+"\t[no test files]\n", uint16(7))
	}
	f.Fuzz(func(t *testing.T, name, output string, fragmentSize uint16) {
		if len(name) > 64*1024 || len(output) > 64*1024 {
			t.Skip("input exceeds 64 KiB")
		}
		want := false
		for lineWithEnding := range strings.SplitAfterSeq(output, "\n") {
			line, ended := strings.CutSuffix(lineWithEnding, "\n")
			fields := strings.Split(strings.TrimSuffix(line, "\r"), "\t")
			if ended && !strings.ContainsAny(name, "\r\n") && len(fields) == 3 &&
				fields[0] == "?   " && fields[1] != "" && fields[1] == name && fields[2] == "[no test files]" {
				want = true
				break
			}
		}
		p := packageResult{name: name}
		width := max(1, int(fragmentSize))
		for i := 0; i < len(output); i += width {
			p.matchNoTestOutput(output[i:min(i+width, len(output))])
		}
		if p.noTestResultLine != want {
			t.Errorf("package %q with output %q in fragments of %d bytes matched = %t, want %t",
				name, output, width, p.noTestResultLine, want)
		}
	})
}

var entityReference = regexp.MustCompile(`&(amp|#\d+);`)

func FuzzMarkdownTableText(f *testing.F) {
	for _, seed := range []string{
		"", "|", "||", "a|b", "|a", "a|", "ordinary", "TestA/b", "é世界", "&", "&amp;", "&#124;", "&#92;n",
		"\\", "\\|", "\\\\|", "\\\\\\|", "\\\\\\\\|", "|\\", "|\\\\", "a\\", "\\n", "\n", "\r", "\r\n", "\n\r",
		"a\nb", "a\rb", "a\r\nb", "a\r\r\nb", "\r\n\r\n", "`|`", "``a|b``", "[a|b](c)", "![a|b](c)", "<a|b>",
		"*a*|_b_|~c~", "\xff|\xfe", "pipe|\xffx", "\t|\x00| |\u0085",
		strings.Repeat("|", maxNameBytes), strings.Repeat("\\|", maxNameBytes/2), strings.Repeat("\r\n", maxNameBytes/2),
		strings.Repeat("é|", maxNameBytes/3),
		"https://example.com/a_b?x=1&y=2", "ftp://h/~u!", "www.example.com/a_b", "wwww.", "www.www.", "(www.x.y)",
		"mailto:a_b@example.com", "a www.x_y", "*www.x", "~www.x", "_www.x", "WWW.x", "ww.w.x", ":", "://",
		"#", "# x", "-", "---", "+", "+ x", "0. zero", "1. x", "0) x", "1234567890. x",
		" ", "    code", "  # x", "\t", "\tx", "[ ] task", "é",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		if len(text) > 2*maxNameBytes {
			t.Skip("input exceeds twice the name ceiling")
		}
		want := strings.NewReplacer("\r\n", `\n`, "\n", `\n`, "\r", `\r`).Replace(text)
		check := func(name, encoded string) {
			t.Helper()
			if strings.ContainsAny(encoded, "|\\\r\n`<>[]*_~!:") {
				t.Fatalf("%s(%q) = %q keeps a structural or inline syntax character", name, text, encoded)
			}
			if strings.Contains(encoded, "www.") {
				t.Fatalf("%s(%q) = %q keeps a www. prefix that starts an autolink", name, text, encoded)
			}
			if strings.Contains(entityReference.ReplaceAllString(encoded, ""), "&") {
				t.Fatalf("%s(%q) = %q holds an ampersand that is not an entity reference", name, text, encoded)
			}
			if got := html.UnescapeString(encoded); got != want {
				t.Fatalf("html.UnescapeString(%s(%q)) = %q, want %q", name, text, got, want)
			}
			if utf8.ValidString(text) && !utf8.ValidString(encoded) {
				t.Fatalf("%s(%q) = %q is not valid UTF-8", name, text, encoded)
			}
		}

		cell := markdownTableText(text)
		check("markdownTableText", cell)
		if again := markdownTableText(text); again != cell {
			t.Fatalf("markdownTableText(%q) is not deterministic: %q then %q", text, cell, again)
		}

		item := markdownListText(text)
		check("markdownListText", item)
		if item != "" && strings.IndexByte(listItemStarts, item[0]) >= 0 {
			t.Fatalf("markdownListText(%q) = %q starts with a block-opening byte %q", text, item, item[0])
		}
		if again := markdownListText(text); again != item {
			t.Fatalf("markdownListText(%q) is not deterministic: %q then %q", text, item, again)
		}
	})
}
