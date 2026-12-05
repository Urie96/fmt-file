package main

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSplitLinesKeepEnds(t *testing.T) {
	cases := []string{
		"",
		"a\n",
		"a\nb",
		"a\r\nb\rc",
		"a\vb\fc\x1cd\x1ee\x85f\u2028g\u2029",
		"no trailing newline",
	}
	for _, in := range cases {
		lines := splitLinesKeepEnds(in)
		if got := strings.Join(lines, ""); got != in {
			t.Errorf("roundtrip(%q) = %q", in, got)
		}
	}
	if got := splitLinesKeepEnds(""); got != nil {
		t.Errorf("empty input: got %#v, want nil", got)
	}
	if got := splitLinesKeepEnds("a\r\nb"); !reflect.DeepEqual(got, []string{"a\r\n", "b"}) {
		t.Errorf("CRLF: got %#v", got)
	}
}

func TestFormatFencedBlocks(t *testing.T) {
	cases := []string{
		// ini 原样透传，正好用来验证围栏扫描不破坏结构
		"x\n```ini\na = 1\n```\ny\n",
		"```ini\r\na\r\n```\r\n",
		"  ```ini\na\n  ```\n",
		// 没有闭合
		"```ini\na\n",
		// 没写语言
		"```\na\n```\n",
		// 没有对应格式化器
		"```nosuchlang\na\n```\n",
		// 多个块 + 中间普通文本
		"a\n```ini\nx\n```\nb\n```ini\ny\n```\nc\n",
	}
	for _, in := range cases {
		if got := formatFencedBlocks(in); got != in {
			t.Errorf("formatFencedBlocks(%q) = %q, want unchanged", in, got)
		}
	}
}

func TestConsoleContinuation(t *testing.T) {
	cases := map[string]bool{
		"foo \\\n":  true,
		"foo |\n":   true,
		"foo &&\n":  true,
		"foo\n":     false,
		"foo":       false,
		"foo \\":    false,
		"\n":        false,
		"a && b\n":  false,
		"foo | x\n": false,
	}
	for line, want := range cases {
		if got := consoleContinuation(line); got != want {
			t.Errorf("consoleContinuation(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestCanonicalLanguage(t *testing.T) {
	cases := map[string]string{
		"  Bash ":  "sh",
		"py":       "python",
		"golang":   "go",
		"rs":       "rust",
		"tsx":      "biome",
		"node":     "biome",
		"markdown": "md",
		"WEIRD":    "weird",
	}
	for in, want := range cases {
		if got := canonicalLanguage(in); got != want {
			t.Errorf("canonicalLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDefaultName(t *testing.T) {
	cases := map[string]string{
		"python":   "_stdin_file.py",
		"golang":   "_stdin_file.go",
		"rust":     "_stdin_file.rs",
		"markdown": "_stdin_file.md",
		"ini":      "_stdin_file.ini",
	}
	for in, want := range cases {
		if got := defaultName(in); got != want {
			t.Errorf("defaultName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseArgs(t *testing.T) {
	lang, formatter, name, help, err := parseArgs([]string{"-l", "go", "-n", "a.go"})
	if err != nil || help || lang != "go" || formatter != "" || name != "a.go" {
		t.Fatalf("unexpected: %q %q %q %v %v", lang, formatter, name, help, err)
	}

	_, formatter, _, _, err = parseArgs([]string{"-f", "golines"})
	if err != nil || formatter != "golines" {
		t.Fatalf("unexpected: %q %v", formatter, err)
	}

	_, _, _, help, err = parseArgs([]string{"-h"})
	if err != nil || !help {
		t.Fatalf("help: %v %v", help, err)
	}

	if _, _, _, _, err = parseArgs([]string{"-l"}); err == nil {
		t.Fatal("expected error for missing value")
	}
	if _, _, _, _, err = parseArgs([]string{"--lang=go"}); err == nil {
		t.Fatal("expected error for unknown option")
	}
}

func TestUnwrapGolines(t *testing.T) {
	funcOut := "package __tmp_package\nfunc __tmp_func() {\nx := 1\n}\n"
	if got, want := unwrapGolines(funcOut, "func __tmp_func() {", "}"), "x := 1\n"; got != want {
		t.Errorf("func wrap: got %q, want %q", got, want)
	}

	pkgOut := "package __tmp_package\n\nvar x = 1\n"
	if got, want := unwrapGolines(pkgOut, "package __tmp_package", ""), "var x = 1\n"; got != want {
		t.Errorf("package wrap: got %q, want %q", got, want)
	}
}

func TestDetectLanguage(t *testing.T) {
	dir := t.TempDir()

	pyFile := filepath.Join(dir, "script")
	if err := os.WriteFile(pyFile, []byte("#!/usr/bin/env python3\nprint(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if lang, err := detectLanguage(pyFile, ""); err != nil || lang != "python" {
		t.Errorf("shebang file: got %q, %v", lang, err)
	}

	missing := filepath.Join(dir, "missing")
	if lang, err := detectLanguage(missing, "#!/bin/bash\necho hi\n"); err != nil || lang != "bash" {
		t.Errorf("stdin shebang: got %q, %v", lang, err)
	}
	if lang, err := detectLanguage(missing, "plain text\n"); err == nil || lang != "" {
		t.Errorf("no shebang: got %q, %v", lang, err)
	}

	if lang, err := detectLanguage("Foo.RS", ""); err != nil || lang != "rs" {
		t.Errorf("extension: got %q, %v", lang, err)
	}
}

// captureRun 用临时文件替换标准流，跑一遍完整入口。
func captureRun(t *testing.T, argv []string, stdin string) (code int, stdout, stderr string) {
	t.Helper()

	in, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := in.WriteString(stdin); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}

	out, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	errOut, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}

	oldIn, oldOut, oldErr := os.Stdin, os.Stdout, os.Stderr
	os.Stdin, os.Stdout, os.Stderr = in, out, errOut
	defer func() { os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr }()

	code = run(argv)

	os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr
	defer in.Close()
	defer out.Close()
	defer errOut.Close()

	if _, err := out.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := errOut.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	outBytes, _ := io.ReadAll(out)
	errBytes, _ := io.ReadAll(errOut)
	return code, string(outBytes), string(errBytes)
}

func TestRunPassthrough(t *testing.T) {
	code, stdout, stderr := captureRun(t, []string{"-l", "ini"}, "a=1\n")
	if code != 0 || stdout != "a=1\n" || stderr != "" {
		t.Fatalf("got code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestRunErrors(t *testing.T) {
	code, stdout, stderr := captureRun(t, nil, "")
	if code != 1 || stdout != "" || !strings.Contains(stderr, "missing --lang and --name") {
		t.Fatalf("missing args: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	code, _, stderr = captureRun(t, []string{"-l", "nosuchlang"}, "")
	if code != 1 || !strings.Contains(stderr, "no formatter for nosuchlang") {
		t.Fatalf("unknown lang: code=%d stderr=%q", code, stderr)
	}

	code, _, stderr = captureRun(t, []string{"-f", "nope"}, "")
	if code != 1 || !strings.Contains(stderr, "formatter nope not config") {
		t.Fatalf("unknown formatter: code=%d stderr=%q", code, stderr)
	}

	code, _, stderr = captureRun(t, []string{"--bad"}, "")
	if code != 1 || !strings.Contains(stderr, "Unknown option: --bad") {
		t.Fatalf("unknown option: code=%d stderr=%q", code, stderr)
	}
}

func TestRunDetectsLanguageFromName(t *testing.T) {
	// 无扩展名且没有 shebang 时报 unable to detect language
	name := filepath.Join(t.TempDir(), "Makefile")
	code, _, stderr := captureRun(t, []string{"-n", name}, "plain\n")
	if code != 1 || !strings.Contains(stderr, "unable to detect language") {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
}
