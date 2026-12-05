// Command fmt-file 把 stdin 交给对应的格式化器，结果写到 stdout。
package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"unicode/utf8"
)

const usageDoc = `fmt-file —— 把 stdin 交给对应的格式化器，结果写到 stdout。

唯一入口是 fmt-file。原 fmt-code-in-md（格式化 Markdown 里的围栏代码块）
不再是独立命令，而是在处理 Markdown 时以内部函数调用的方式完成。

用法：
    fmt-file -l <lang> [-n <name>]   # 按语言（可配合文件名）格式化 stdin
    fmt-file -f <formatter>          # 使用指定的特殊格式化器（目前支持 golines）

选项：
    -l, --lang       语言名（通常直接传编辑器的 filetype），缺省时按 -n 的扩展名推断
    -n, --name       文件名或 basename，用于让格式化器推断语法/起始名
    -f, --formatter  特殊格式化器，与 -l 互斥

各个外部格式化器（nixfmt/shfmt/ruff/biome/prettierd/...）从 PATH 里查找。`

const usageLine = "usage: fmt-file [-l lang] [-n name] | fmt-file -f formatter"

// ---------------------------------------------------------------------------
// 异常与子进程
// ---------------------------------------------------------------------------

// userError 是参数/语言之类的问题，直接把消息打到 stderr 并退出。
type userError struct {
	msg  string
	code int
}

func (e *userError) Error() string { return e.msg }

func userErr(msg string) error {
	return &userError{msg: msg, code: 1}
}

// formatterError 表示外部格式化器执行失败。
type formatterError struct {
	cmd    []string
	code   int
	stdout string
	stderr string
}

func (e *formatterError) Error() string {
	return fmt.Sprintf("%s exited with code %d", e.cmd[0], e.code)
}

// runCmd 把 text 从 stdin 喂给 cmd，返回 stdout；非零退出码返回 formatterError。
func runCmd(cmd []string, text string) (string, error) {
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Stdin = strings.NewReader(text)
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr

	err := c.Run()
	if err == nil {
		return stdout.String(), nil
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return "", &formatterError{
			cmd:    cmd,
			code:   exitErr.ExitCode(),
			stdout: stdout.String(),
			stderr: stderr.String(),
		}
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return "", &formatterError{
			cmd:    cmd,
			code:   127,
			stderr: cmd[0] + ": command not found\n",
		}
	}
	return "", err
}

// runWithTempfile 用于只认文件路径的格式化器：写临时文件再调用。
//
// readBack=true 表示格式化器是就地改写（如 go work edit -fmt），
// 需要把改写后的文件内容读回来当结果。
func runWithTempfile(
	text string,
	suffix string,
	cmd func(path string) []string,
	readBack bool,
) (string, error) {
	f, err := os.CreateTemp("", "fmt-file-*"+suffix)
	if err != nil {
		return "", err
	}
	path := f.Name()
	defer os.Remove(path)

	if _, err := f.WriteString(text); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}

	out, err := runCmd(cmd(path), "")
	if err != nil {
		return "", err
	}
	if readBack {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		out = string(data)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 具体格式化器
// ---------------------------------------------------------------------------

type formatter func(text, name string) (string, error)

func fmtClang(text, name string) (string, error) {
	return runCmd(
		[]string{"clang-format", "--assume-filename=" + name, "--Wno-error=unknown"},
		text,
	)
}

func fmtPrettier(text, name string) (string, error) {
	return runCmd([]string{"prettierd", name}, text)
}

func fmtBiome(text, name string) (string, error) {
	return runCmd(
		[]string{
			"biome",
			"format",
			"--stdin-file-path", name,
			"--indent-style", "space",
		},
		text,
	)
}

func fmtJSON(text, name string) (string, error) {
	// 原来是固定用一个 .jsonc 路径，让 biome 按 JSONC 解析
	return fmtBiome(text, "a.jsonc")
}

func fmtThrift(text, name string) (string, error) {
	return runWithTempfile(
		text, ".thrift", func(p string) []string {
			return []string{"thrift-fmt", "-i", "2", "--no-patch", p}
		}, false,
	)
}

func fmtJust(text, name string) (string, error) {
	return runWithTempfile(text, "", func(p string) []string {
		return []string{"just", "--dump", "-f", p}
	}, false)
}

func fmtProto(text, name string) (string, error) {
	return runWithTempfile(text, ".proto", func(p string) []string {
		return []string{"buf", "format", p}
	}, false)
}

func fmtGowork(text, name string) (string, error) {
	return runWithTempfile(text, ".work", func(p string) []string {
		return []string{"go", "work", "edit", "-fmt", p}
	}, true)
}

func fmtXML(text, name string) (string, error) {
	return runWithTempfile(text, ".xml", func(p string) []string {
		return []string{"xmllint", "--format", p}
	}, false)
}

func fmtStylua(text, name string) (string, error) {
	return runCmd(
		[]string{
			"stylua",
			"--indent-type", "Spaces",
			"--indent-width", "2",
			"--quote-style", "AutoPreferSingle",
			"--line-endings", "Unix",
			"--call-parentheses", "None",
			"--column-width", "120",
			"--collapse-simple-statement", "Always",
			"-",
		},
		text,
	)
}

// formatters 是「语言 -> 格式化器」。key 是规范语言名，别名在 languageGroups 里归一化。
var formatters = map[string]formatter{
	"nix": func(text, name string) (string, error) {
		return runCmd([]string{"nixfmt", "-"}, text)
	},
	"sh": func(text, name string) (string, error) {
		return runCmd([]string{"shfmt", "-i", "2", "-"}, text)
	},
	"fish": func(text, name string) (string, error) {
		return runCmd([]string{"fish_indent"}, text)
	},
	"sql": func(text, name string) (string, error) {
		return runCmd([]string{"sqlfluff", "format", "--dialect=ansi", "-"}, text)
	},
	"toml": func(text, name string) (string, error) {
		return runCmd(
			[]string{
				"taplo", "fmt",
				"--option", "inline_table_expand=false",
				"--option", "align_entries=true",
				"--option", "indent_tables=true",
				"-",
			},
			text,
		)
	},
	"go": func(text, name string) (string, error) {
		return runCmd([]string{"gofumpt"}, text)
	},
	"python": func(text, name string) (string, error) {
		return runCmd([]string{"ruff", "format", "--stdin-filename", name, "-"}, text)
	},
	"nginx": func(text, name string) (string, error) {
		return runCmd([]string{"nginxfmt", "-i", "2", "-"}, text)
	},
	"d2": func(text, name string) (string, error) {
		return runCmd([]string{"d2", "fmt", "-"}, text)
	},
	"java": func(text, name string) (string, error) {
		return runCmd([]string{"google-java-format", "-"}, text)
	},
	"lua": fmtStylua,
	"rust": func(text, name string) (string, error) {
		return runCmd([]string{"rustfmt", "--edition", "2018"}, text)
	},
	"swift": func(text, name string) (string, error) {
		return runCmd([]string{"swiftformat", "--output", "stdout", "--quiet"}, text)
	},
	"http": func(text, name string) (string, error) {
		return runCmd([]string{"kulala-fmt", "format", "--stdin"}, text)
	},
	"json":     fmtJSON,
	"biome":    fmtBiome,
	"prettier": fmtPrettier,
	"md":       fmtPrettier,
	"c":        fmtClang,
	"thrift":   fmtThrift,
	"just":     fmtJust,
	"proto":    fmtProto,
	"gowork":   fmtGowork,
	"xml":      fmtXML,
	// 暂时没有可用格式化器，原样透传
	"kdl": func(text, name string) (string, error) { return text, nil },
	"ini": func(text, name string) (string, error) { return text, nil },
}

type languageGroup struct {
	canonical string
	names     []string
}

// languageGroups 记录规范语言名到该组下所有写法的映射。
var languageGroups = []languageGroup{
	{"sh", []string{"sh", "bash", "shellscript", "zsh"}},
	{"python", []string{"python", "py", "ipynb"}},
	{"go", []string{"go", "golang"}},
	{"rust", []string{"rust", "rs"}},
	{"nginx", []string{"nginx", "conf"}},
	{"c", []string{"c", "cc", "h", "hpp", "cpp", "hh", "arduino", "ino"}},
	{"biome", []string{
		"jsonc", "js", "ts", "jsx", "tsx", "mjs", "mts",
		"typescriptreact", "javascriptreact", "typescript", "javascript", "css",
	}},
	{"prettier", []string{"vue", "scss", "less", "html", "yaml", "yml"}},
	{"md", []string{"md", "markdown"}},
}

var aliases = func() map[string]string {
	m := make(map[string]string)
	for _, g := range languageGroups {
		for _, name := range g.names {
			m[name] = g.canonical
		}
	}
	// #!/usr/bin/env node 这类 shebang 的兜底
	m["node"] = "biome"
	return m
}()

func canonicalLanguage(language string) string {
	lang := strings.ToLower(strings.TrimSpace(language))
	if canonical, ok := aliases[lang]; ok {
		return canonical
	}
	return lang
}

// ---------------------------------------------------------------------------
// Markdown 围栏代码块
// ---------------------------------------------------------------------------

var (
	fenceOpen  = regexp.MustCompile("^\\s*```\\s*(\\w+)\\s*$")
	fenceClose = regexp.MustCompile("^\\s*```\\s*$")
)

// formatText 按语言格式化一段文本。nested=true 表示这是 Markdown 内部的代码块。
func formatText(language, name, text string, nested bool) (string, error) {
	canonical := canonicalLanguage(language)
	f, ok := formatters[canonical]
	if !ok {
		return "", userErr("no formatter for " + language)
	}
	// Markdown：先格式化围栏里的代码块，再交给 prettier 排版。
	// prettier 放在最后，它会把嵌套代码块的内容重新缩进到正确位置。
	// nested 时不再递归处理代码块，避免 md 套 md 时无限递归。
	if canonical == "md" && !nested {
		text = formatFencedBlocks(text)
	}
	return f(text, name)
}

// formatBlock 格式化 Markdown 里的一个代码块，失败时保留原文。
//
// 这里用该语言自己的默认文件名（_stdin_file.xxx），不能用外层 Markdown 的名字，
// 否则 ruff/biome/prettierd 会按 .md 去处理导致代码块被跳过。
func formatBlock(language string, codeLines []string) string {
	if language == "console" {
		return formatConsole(codeLines)
	}
	text := strings.Join(codeLines, "")
	out, err := formatText(language, defaultName(language), text, true)
	if err != nil {
		return text
	}
	return out
}

// consoleContinuation 判断 console 代码块中的一行是否以上述续行符结尾。
func consoleContinuation(line string) bool {
	if !strings.HasSuffix(line, "\n") {
		return false
	}
	body := line[:len(line)-1]
	return strings.HasSuffix(body, "\\") ||
		strings.HasSuffix(body, "|") ||
		strings.HasSuffix(body, "&&")
}

// formatConsole 把 console 代码块里以 "$ " 开头的命令（含续行）交给 shfmt。
func formatConsole(codeLines []string) string {
	var out strings.Builder
	i := 0
	for i < len(codeLines) {
		if !strings.HasPrefix(codeLines[i], "$ ") {
			out.WriteString(codeLines[i])
			i++
			continue
		}
		// 一直吃到第一个不以 \ | && 结尾的行（含该行）
		j := i
		for j < len(codeLines) && consoleContinuation(codeLines[j]) {
			j++
		}
		end := j + 1
		if end > len(codeLines) {
			end = len(codeLines)
		}
		bashCode := make([]string, 0, end-i)
		bashCode = append(bashCode, codeLines[i][2:])
		bashCode = append(bashCode, codeLines[i+1:end]...)
		out.WriteString("$ " + formatBlock("sh", bashCode))
		i = j + 1
	}
	return out.String()
}

// formatFencedBlocks 把 Markdown 中带语言标注的 ```lang 代码块格式化，其余内容原样保留。
func formatFencedBlocks(text string) string {
	lines := splitLinesKeepEnds(text)
	var out strings.Builder
	i := 0
	for i < len(lines) {
		match := fenceOpen.FindStringSubmatch(trimLineEnd(lines[i]))
		if match == nil {
			out.WriteString(lines[i])
			i++
			continue
		}
		j := i + 1
		for j < len(lines) && !fenceClose.MatchString(trimLineEnd(lines[j])) {
			j++
		}
		if j >= len(lines) {
			// 围栏没有闭合，后面的内容原样输出
			for _, line := range lines[i:] {
				out.WriteString(line)
			}
			break
		}
		out.WriteString(lines[i])
		out.WriteString(formatBlock(match[1], lines[i+1:j]))
		out.WriteString(lines[j])
		i = j + 1
	}
	return out.String()
}

func trimLineEnd(line string) string {
	return strings.TrimRight(line, "\r\n")
}

// splitLinesKeepEnds 等价于 Python 的 str.splitlines(keepends=True)，
// 保证把结果拼回去和原文完全一致。
func splitLinesKeepEnds(s string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '\r':
			end := i + size
			if end < len(s) && s[end] == '\n' {
				end++
			}
			lines = append(lines, s[start:end])
			i, start = end, end
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			lines = append(lines, s[start:i+size])
			i += size
			start = i
		default:
			i += size
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

// ---------------------------------------------------------------------------
// -f 指定的特殊格式化器
// ---------------------------------------------------------------------------

var (
	rePackage = regexp.MustCompile(`(^|\n)package`)
	reFunc    = regexp.MustCompile(`(^|\n)func`)
)

// fmtGolines：选中的可能只是代码片段，先用 package/func 包一层再格式化，最后拆掉。
func fmtGolines(text string) (string, error) {
	text = strings.TrimRight(text, "\n")
	hasPackage := rePackage.MatchString(text)
	hasFunc := reFunc.MatchString(text)

	if !hasFunc {
		header := "func __tmp_func() {"
		wrapped := "package __tmp_package\n" + header + "\n" + text + "\n}\n"
		out, err := runCmd([]string{"golines", "--base-formatter=gofmt"}, wrapped)
		if err != nil {
			return "", err
		}
		return unwrapGolines(out, header, "}"), nil
	}
	if !hasPackage {
		header := "package __tmp_package"
		out, err := runCmd([]string{"golines", "--base-formatter=gofmt"}, header+"\n"+text+"\n")
		if err != nil {
			return "", err
		}
		return unwrapGolines(out, header, ""), nil
	}
	return runCmd([]string{"golines", "--base-formatter=gofmt"}, text+"\n")
}

func unwrapGolines(out, header, close string) string {
	lines := strings.Split(out, "\n")
	for idx, line := range lines {
		if line == header {
			lines = lines[idx+1:]
			break
		}
	}
	// gofmt 会在 package 子句和 func 声明之间插一个空行
	if len(lines) > 0 && lines[0] == "" {
		lines = lines[1:]
	}
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if close != "" && len(lines) > 0 && lines[len(lines)-1] == close {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n") + "\n"
}

var specialFormatters = map[string]func(text string) (string, error){
	"golines": fmtGolines,
}

// ---------------------------------------------------------------------------
// 语言/文件名的推断
// ---------------------------------------------------------------------------

// defaultNameExt 是没给 -n 时用的默认文件名扩展名。
var defaultNameExt = map[string]string{
	"javascript":      "js",
	"typescript":      "ts",
	"markdown":        "md",
	"python":          "py",
	"golang":          "go",
	"rust":            "rs",
	"typescriptreact": "tsx",
	"javascriptreact": "jsx",
	"arduino":         "ino",
}

// shebangLangs 按无扩展名文件的 shebang 猜语言（顺序有意义：bash 要在 sh 之前）。
var shebangLangs = []struct {
	needle string
	lang   string
}{
	{"bash", "bash"},
	{"fish", "fish"},
	{"node", "node"},
	{"python", "python"},
	{"sh", "sh"},
}

func defaultName(language string) string {
	ext, ok := defaultNameExt[language]
	if !ok {
		ext = language
	}
	return "_stdin_file." + ext
}

func firstLineOfFile(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()

	line, err := bufio.NewReader(f).ReadString('\n')
	if err != nil && line == "" {
		return "", false
	}
	return line, true
}

func detectLanguage(name, stdinText string) (string, error) {
	ext := ""
	if idx := strings.LastIndex(name, "."); idx >= 0 {
		ext = strings.ToLower(name[idx+1:])
	}
	if ext != "" {
		return ext, nil
	}

	// 没有扩展名：先看磁盘上的同名文件，再看 stdin 的第一行
	candidates := make([]string, 0, 2)
	if line, ok := firstLineOfFile(name); ok {
		candidates = append(candidates, line)
	}
	firstStdin := stdinText
	if idx := strings.IndexByte(stdinText, '\n'); idx >= 0 {
		firstStdin = stdinText[:idx]
	}
	candidates = append(candidates, firstStdin)

	for _, line := range candidates {
		if line == "" {
			continue
		}
		for _, s := range shebangLangs {
			if strings.Contains(line, s.needle) {
				return s.lang, nil
			}
		}
	}
	return "", userErr("unable to detect language")
}

// fixLang 补齐语言和文件名，对应原来 bash 里的 fix_lang。
func fixLang(language, name, stdinText string) (string, string, error) {
	if language == "" {
		if name == "" {
			return "", "", userErr("unable to detect language")
		}
		var err error
		language, err = detectLanguage(name, stdinText)
		if err != nil {
			return "", "", err
		}
	}
	if name == "" {
		name = defaultName(language)
	}
	return language, name, nil
}

// ---------------------------------------------------------------------------
// 入口
// ---------------------------------------------------------------------------

func parseArgs(argv []string) (language, formatter, name string, help bool, err error) {
	for i := 0; i < len(argv); {
		arg := argv[i]
		switch arg {
		case "-h", "--help":
			return "", "", "", true, nil
		case "-l", "--lang", "-f", "--formatter", "-n", "--name":
			if i+1 >= len(argv) {
				return "", "", "", false, userErr("Unknown option: " + arg + "\n" + usageLine)
			}
			value := argv[i+1]
			switch arg {
			case "-l", "--lang":
				language = value
			case "-f", "--formatter":
				formatter = value
			default:
				name = value
			}
			i += 2
		default:
			return "", "", "", false, userErr("Unknown option: " + arg + "\n" + usageLine)
		}
	}
	return language, formatter, name, false, nil
}

func run(argv []string) int {
	language, formatter, name, help, err := parseArgs(argv)
	if help {
		fmt.Println(usageDoc)
		return 0
	}
	if err != nil {
		return report(err)
	}
	if language == "" && name == "" && formatter == "" {
		return report(userErr("missing --lang and --name"))
	}

	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	text := string(data)

	var result string
	if formatter != "" {
		special, ok := specialFormatters[formatter]
		if !ok {
			return report(userErr("formatter " + formatter + " not config"))
		}
		result, err = special(text)
	} else {
		language, name, err = fixLang(language, name, text)
		if err == nil {
			result, err = formatText(language, name, text, false)
		}
	}
	if err != nil {
		return report(err)
	}

	if _, err := io.WriteString(os.Stdout, result); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func report(err error) int {
	var ue *userError
	if errors.As(err, &ue) {
		fmt.Fprintln(os.Stderr, ue.msg)
		return ue.code
	}

	var fe *formatterError
	if errors.As(err, &fe) {
		// 和 bash 版本一致：出错时把子进程的 stdout/stderr 原样透传，并返回它的退出码
		if fe.stdout != "" {
			io.WriteString(os.Stdout, fe.stdout)
		}
		if fe.stderr != "" {
			io.WriteString(os.Stderr, fe.stderr)
		}
		return fe.code
	}

	fmt.Fprintln(os.Stderr, err)
	return 1
}

func main() {
	os.Exit(run(os.Args[1:]))
}
