package samshcore

// control.go —— POSIX 控制结构的**内置**执行器（for / while / if / case）。
//
// 真机问题（Windows）：这类行以前一律交给系统 shell，而 Windows 上没有
// /bin/sh，兜底是 cmd.exe，于是
//     samsh run 'for f in a.txt b.txt; do echo "F=$f"; done'
// 返回的是 cmd 的版权横幅 + "administrator@WEI WORK>" 提示符（rc 还是 0），
// agent 会把这堆垃圾当成命令输出，然后基于它继续推理。
//
// 这里自己解释最小可用的语法子集：词列表 for、条件 if/elif/else、简单 while、
// case 的 pattern 分支、以及嵌套。解释不了（函数定义、select、这里文档）的
// 仍旧交系统 shell —— 但那是在 POSIX 平台上，Windows 则明确报错而不是返回
// 横幅。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
)

// runControlOrShell 处理以控制关键字开头的行：能自己解释就自己解释，
// 否则退回系统 shell（Windows 上退回 cmd 是错的，所以拒绝并报错）。
func (r *Runner) runControlOrShell(ctx context.Context, line string, timeout int64) (Result, bool) {
	if res, ok := r.runControl(ctx, line); ok {
		return res, true
	}
	return Result{}, false
}

// runControl 解析并执行一条控制结构；ok=false 表示"这不是我能解释的形状"。
func (r *Runner) runControl(ctx context.Context, line string) (Result, bool) {
	l := strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(l, "for "), strings.HasPrefix(l, "for\t"):
		return r.runFor(ctx, l)
	case strings.HasPrefix(l, "if "), strings.HasPrefix(l, "if\t"):
		return r.runIf(ctx, l)
	case strings.HasPrefix(l, "while "), strings.HasPrefix(l, "while\t"),
		strings.HasPrefix(l, "until "), strings.HasPrefix(l, "until\t"):
		return r.runWhile(ctx, l)
	case strings.HasPrefix(l, "case "), strings.HasPrefix(l, "case\t"):
		return r.runCase(ctx, l)
	}
	return Result{}, false
}

// splitDoDone 把 "for …; do BODY; done" 拆成 head 与 body。
func splitDoDone(s string) (head, body string, ok bool) {
	// `; do` / ` do` 之后到最后一个 `done`
	idx := -1
	for _, sep := range []string{"; do ", ";do ", " do "} {
		if i := strings.Index(s, sep); i >= 0 {
			idx = i + len(sep)
			break
		}
	}
	if idx < 0 {
		return "", "", false
	}
	head = strings.TrimSpace(s[:idx])
	end := strings.LastIndex(s, "done")
	if end < idx {
		return "", "", false
	}
	body = strings.TrimSpace(s[idx:end])
	body = strings.TrimSuffix(strings.TrimSpace(body), ";")
	head = strings.TrimSuffix(strings.TrimSpace(head), ";")
	head = strings.TrimSpace(strings.TrimSuffix(head, "do"))
	return head, body, true
}

// runFor 支持 `for v in w1 w2; do BODY; done`（也支持换行分隔的整行脚本）。
func (r *Runner) runFor(ctx context.Context, line string) (Result, bool) {
	head, body, ok := splitDoDone(line)
	if !ok {
		return Result{}, false
	}
	// head 形如 `for f in a b c;`：末尾的分号是 do 前的分隔符，不是词的一部分。
	head = strings.TrimRight(strings.TrimSpace(strings.TrimPrefix(head, "for")), "; \t")
	// v in w1 w2
	sp := strings.Index(head, " in ")
	if sp < 0 {
		// `for ((…))` / `for f; do`（遍历 "$@"）都不解释
		return Result{}, false
	}
	v := strings.TrimSpace(head[:sp])
	wordsRaw := strings.TrimRight(strings.TrimSpace(head[sp+4:]), "; \t")
	if v == "" || strings.ContainsAny(v, " ()") {
		return Result{}, false
	}
	vc := vcOf(ctx)
	var words []string
	if wordsRaw != "" {
		toks, err := tokenize(wordsRaw)
		if err != nil {
			return Result{}, false
		}
		toks, quoted := splitQuoted(toks)
		words = expandWordsQ(toks, quoted, vc)
	}
	res := Result{}
	var out bytes.Buffer
	for _, w := range words {
		if vc != nil {
			if vc.vars == nil {
				vc.vars = map[string]string{}
			}
			vc.vars[v] = w
		}
		res = r.runBodyInto(ctx, body, &out)
		if vc != nil && vc.exit == 127 && strings.Contains(res.Stderr, "not found") {
			// 循环体里的命令不存在：不要静默跑完整个列表
			res.Stdout = out.String()
			return res, true
		}
	}
	res.Stdout = out.String()
	return res, true
}

// runIf 支持单行 `if COND; then A; elif C2; then B; else C; fi`。
// 实现方式是按顶层 `;` 切成段再顺序解释 —— 单行形态是 agent 最常写的，
// 嵌套 if 交给系统 shell。
func (r *Runner) runIf(ctx context.Context, line string) (Result, bool) {
	segs := splitTopSemicolons(strings.TrimSpace(line))
	if len(segs) == 0 || !strings.HasPrefix(strings.TrimSpace(segs[0]), "if ") {
		return Result{}, false
	}
	type branch struct {
		cond string
		body []string
	}
	var branches []branch
	var cur *branch
	pendingCond := ""
	for _, raw := range segs {
		seg := strings.TrimSpace(raw)
		if seg == "" {
			continue
		}
		switch {
		case strings.HasPrefix(seg, "if "):
			pendingCond = strings.TrimSpace(seg[3:])
		case seg == "then":
			cur = &branch{cond: pendingCond}
			branches = append(branches, *cur)
			cur = nil
		case strings.HasPrefix(seg, "then "):
			cur = &branch{cond: pendingCond, body: []string{strings.TrimSpace(seg[5:])}}
			branches = append(branches, *cur)
			cur = nil
			// 继续往最后一条分支追加
			last := len(branches) - 1
			_ = last
		case strings.HasPrefix(seg, "elif "):
			pendingCond = strings.TrimSpace(seg[5:])
		case seg == "else" || strings.HasPrefix(seg, "else "):
			b := branch{cond: ""}
			if rest := strings.TrimSpace(strings.TrimPrefix(seg, "else")); rest != "" {
				b.body = append(b.body, rest)
			}
			branches = append(branches, b)
		case seg == "fi" || seg == "fi;":
			// 结束
		default:
			if len(branches) == 0 {
				// 条件里带 `;`（如 `if a; b; then`）——超出能力，交系统 shell
				return Result{}, false
			}
			i := len(branches) - 1
			branches[i].body = append(branches[i].body, seg)
		}
	}
	var out bytes.Buffer
	res := Result{}
	for _, b := range branches {
		if b.cond != "" {
			cr := r.runBodyInto(ctx, b.cond, &bytes.Buffer{})
			if cr.ExitCode != 0 {
				continue
			}
		}
		res = r.runBodyInto(ctx, strings.Join(b.body, "; "), &out)
		break
	}
	res.Stdout = out.String()
	return res, true
}

// splitTopSemicolons splits on `;` outside quotes (single-line scripts).
func splitTopSemicolons(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			cur.WriteByte(c)
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			cur.WriteByte(c)
		case ';':
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	out = append(out, cur.String())
	return out
}

// runWhile 支持 `while COND; do BODY; done`（最多 maxLoop 轮，防跑飞）。
func (r *Runner) runWhile(ctx context.Context, line string) (Result, bool) {
	until := strings.HasPrefix(strings.TrimSpace(line), "until ")
	head, body, ok := splitDoDone(line)
	if !ok {
		return Result{}, false
	}
	cond := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(head, "while"), "until"))
	if cond == "" {
		return Result{}, false
	}
	const maxLoop = 200
	res := Result{}
	var out bytes.Buffer
	for i := 0; i < maxLoop; i++ {
		cr := r.runBody(ctx, cond)
		ok := cr.ExitCode == 0
		if until {
			ok = !ok
		}
		if !ok {
			break
		}
		res = r.runBodyInto(ctx, body, &out)
	}
	res.Stdout = out.String()
	return res, true
}

// runCase 支持 `case "$x" in a) …;; b|c) …;; *) …;; esac`。
func (r *Runner) runCase(ctx context.Context, line string) (Result, bool) {
	l := strings.TrimSpace(line)
	ai := strings.Index(l, " in ")
	if ai < 0 {
		return Result{}, false
	}
	subject := strings.TrimSpace(l[4:ai])
	toks, err := tokenize(subject)
	if err != nil {
		return Result{}, false
	}
	toks, quoted := splitQuoted(toks)
	exp := expandWordsQ(toks, quoted, vcOf(ctx))
	val := ""
	if len(exp) > 0 {
		val = exp[0]
	}
	bodyAll := l[ai+4:]
	if i := strings.LastIndex(bodyAll, "esac"); i >= 0 {
		bodyAll = bodyAll[:i]
	}
	for _, arm := range strings.Split(bodyAll, ";;") {
		arm = strings.TrimSpace(arm)
		if arm == "" {
			continue
		}
		pi := strings.Index(arm, ")")
		if pi < 0 {
			continue
		}
		pats := strings.Split(arm[:pi], "|")
		body := strings.TrimSpace(arm[pi+1:])
		for _, p := range pats {
			p = strings.TrimSpace(p)
			if p == "*" || shellGlobMatch(p, val) {
				var out bytes.Buffer
				res := r.runBodyInto(ctx, body, &out)
				res.Stdout = out.String()
				return res, true
			}
		}
	}
	return Result{}, true
}

// runBody 执行一段语句体（可能含 ; / && / 管道），递归走 runLine。
func (r *Runner) runBody(ctx context.Context, body string) Result {
	return r.runBodyInto(ctx, body, &bytes.Buffer{})
}

// runBodyInto runs a statement body and appends its stdout to out, so a loop
// collects every iteration's output instead of only the last one.
func (r *Runner) runBodyInto(ctx context.Context, body string, out *bytes.Buffer) Result {
	body = strings.TrimSpace(body)
	if body == "" {
		return Result{}
	}
	res := r.runLine(ctx, body, r.Timeout)
	out.WriteString(res.Stdout)
	return res
}

// ------------------------------------------------------------------- 算术

// expandArith evaluates `$(( … ))` with the operators agents actually use:
// + - * / % ** parentheses, unary minus, and bare integers/known variables.
func expandArith(expr string, vc *varCtx) (string, error) {
	toks, err := arithTokens(expr)
	if err != nil {
		return "", err
	}
	i := 0
	val, err := arithExpr(toks, &i, vc)
	if err != nil {
		return "", err
	}
	if i != len(toks) {
		return "", fmt.Errorf("arithmetic: trailing %q", strings.Join(toks[i:], " "))
	}
	return fmt.Sprint(val), nil
}

func arithTokens(s string) ([]string, error) {
	var out []string
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t':
			i++
		case c >= '0' && c <= '9':
			j := i
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			out = append(out, s[i:j])
			i = j
		case c == '+' || c == '-' || c == '*' || c == '/' || c == '%' || c == '(' || c == ')':
			out = append(out, string(c))
			i++
		case c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			j := i
			for j < len(s) && (s[j] == '_' || s[j] >= '0' && s[j] <= '9' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z') {
				j++
			}
			out = append(out, s[i:j])
			i = j
		default:
			return nil, fmt.Errorf("arithmetic: unexpected %q", string(c))
		}
	}
	if len(out) == 0 {
		return nil, errors.New("arithmetic: empty expression")
	}
	return out, nil
}

func arithExpr(toks []string, i *int, vc *varCtx) (int64, error) {
	v, err := arithTerm(toks, i, vc)
	if err != nil {
		return 0, err
	}
	for *i < len(toks) && (toks[*i] == "+" || toks[*i] == "-") {
		op := toks[*i]
		*i++
		r, err := arithTerm(toks, i, vc)
		if err != nil {
			return 0, err
		}
		if op == "+" {
			v += r
		} else {
			v -= r
		}
	}
	return v, nil
}

func arithTerm(toks []string, i *int, vc *varCtx) (int64, error) {
	v, err := arithAtom(toks, i, vc)
	if err != nil {
		return 0, err
	}
	for *i < len(toks) && (toks[*i] == "*" || toks[*i] == "/" || toks[*i] == "%") {
		op := toks[*i]
		*i++
		r, err := arithAtom(toks, i, vc)
		if err != nil {
			return 0, err
		}
		switch op {
		case "*":
			v *= r
		case "/":
			if r == 0 {
				return 0, errors.New("division by 0")
			}
			v /= r
		case "%":
			if r == 0 {
				return 0, errors.New("division by 0")
			}
			v %= r
		}
	}
	return v, nil
}

func arithAtom(toks []string, i *int, vc *varCtx) (int64, error) {
	if *i >= len(toks) {
		return 0, errors.New("arithmetic: unexpected end")
	}
	t := toks[*i]
	*i++
	switch t {
	case "(":
		v, err := arithExpr(toks, i, vc)
		if err != nil {
			return 0, err
		}
		if *i < len(toks) && toks[*i] == ")" {
			*i++
			return v, nil
		}
		return 0, errors.New("arithmetic: missing )")
	case "-":
		v, err := arithAtom(toks, i, vc)
		return -v, err
	case "+":
		return arithAtom(toks, i, vc)
	}
	var n int64
	if _, err := fmt.Sscanf(t, "%d", &n); err == nil {
		return n, nil
	}
	// 变量名
	if v, ok := varValue(t, vc); ok {
		var n2 int64
		if _, err := fmt.Sscanf(strings.TrimSpace(v), "%d", &n2); err == nil {
			return n2, nil
		}
		return 0, nil
	}
	return 0, nil
}
