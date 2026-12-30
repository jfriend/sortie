package prompt

import (
	"maps"
	"strconv"
	"strings"
	"text/template/parse"
)

// taintKind tracks what a template value may hold: the render data
// map, the issue map within it, its blocker list, a derived value
// that took a tainted argument, a known clean value, or a value the
// walker cannot prove anything about.
type taintKind int

const (
	taintNone taintKind = iota
	taintRoot
	taintIssue
	taintBlocked
	taintAny
	taintUnknown
)

// tainted reports whether a value of this kind counts as a use when
// it is read as a whole: printed, passed to a function or pipeline,
// ranged over, or handed to a template call.
func (k taintKind) tainted() bool {
	return k == taintRoot || k == taintIssue || k == taintBlocked || k == taintAny
}

// unionTaint merges two possible kinds for one variable. Differing
// tainted kinds widen to taintAny: the value may be a derived value
// carrying the blocker list, which the walker cannot rule out.
func unionTaint(a, b taintKind) taintKind {
	switch {
	case a == b:
		return a
	case a == taintNone:
		return b
	case b == taintNone:
		return a
	default:
		return taintAny
	}
}

// blockedByEnv is the walker environment of one template scope.
// Dot is rebound by with and range bodies, while dollar always
// names the value the current template was invoked with. Variables
// are tracked flow-insensitively by name (see
// [blockedByWalker.computeVarTaint]), because a reassignment in any
// branch or iteration can reach a use anywhere else in the template.
type blockedByEnv struct {
	dot    taintKind
	dollar taintKind
}

// evalMode says whether a tainted value in the evaluated expression
// counts as a use. Binding contexts (a declaration right-hand side,
// a with pipeline, a template call argument) only bind the value, so
// they do not count it.
type evalMode int

const (
	modeValue evalMode = iota
	modeBind
)

// blockedByWalker decides whether a template uses the issue's blocker
// list. It follows field chains, whole-value uses and template calls
// over a flow-insensitive variable taint fixed point, erring toward
// a use whenever it meets a value or node it cannot prove does not
// reach the list: an unnecessary blocker read is acceptable, a
// missed one is not, because the prompt would render an unresolved
// list as empty.
type blockedByWalker struct {
	tmpl    *Template
	uses    bool
	visited map[blockedByVisit]struct{}
	vars    map[string]taintKind
}

type blockedByVisit struct {
	name string
	at   taintKind
}

// computeUsesBlockedBy first computes, to a fixed point, which
// variable names may ever hold a tainted value anywhere in this
// template set, then walks the main tree for a use.
func (t *Template) computeUsesBlockedBy() bool {
	tree := t.Tree()
	if tree == nil || tree.Root == nil {
		return true
	}
	w := &blockedByWalker{
		tmpl:    t,
		visited: make(map[blockedByVisit]struct{}),
		vars:    make(map[string]taintKind),
	}
	w.computeVarTaint()
	w.walkNode(tree.Root, blockedByEnv{dot: taintRoot, dollar: taintRoot})
	return w.uses
}

// computeVarTaint unions the taint of every assignment to each
// variable name across every tree of the template set: declarations
// and reassignments in any branch, loop body or pipe, in any order.
// A partial's dot and dollar are unknown at scan time, so they count
// as taintAny there; the main tree's dot is the root. The scan
// repeats until no variable's taint changes, which terminates
// because taint only widens and there are finitely many names.
func (w *blockedByWalker) computeVarTaint() {
	type scannedTree struct {
		root   *parse.ListNode
		dot    taintKind
		dollar taintKind
	}
	var trees []scannedTree
	seen := make(map[*parse.Tree]struct{})
	main := w.tmpl.Tree()
	for _, tmpl := range w.tmpl.tmpl.Templates() {
		tree := tmpl.Tree
		if tree == nil || tree.Root == nil {
			continue
		}
		if _, dup := seen[tree]; dup {
			continue
		}
		seen[tree] = struct{}{}
		dot := taintAny
		if tree == main {
			dot = taintRoot
		}
		trees = append(trees, scannedTree{root: tree.Root, dot: dot, dollar: dot})
	}
	for {
		before := make(map[string]taintKind, len(w.vars))
		maps.Copy(before, w.vars)
		for _, tr := range trees {
			w.scanNode(tr.root, tr.dot, tr.dollar)
		}
		if taintMapsEqual(before, w.vars) {
			return
		}
	}
}

func taintMapsEqual(a, b map[string]taintKind) bool {
	if len(a) != len(b) {
		return false
	}
	for name, kind := range a {
		if b[name] != kind {
			return false
		}
	}
	return true
}

func (w *blockedByWalker) scanNode(node parse.Node, dot, dollar taintKind) {
	switch n := node.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, child := range n.Nodes {
			w.scanNode(child, dot, dollar)
		}
	case *parse.ActionNode:
		w.scanPipe(n.Pipe, dot, dollar, false)
	case *parse.IfNode:
		w.scanPipe(n.Pipe, dot, dollar, false)
		w.scanNode(n.List, dot, dollar)
		w.scanNode(n.ElseList, dot, dollar)
	case *parse.WithNode:
		kind := w.scanPipe(n.Pipe, dot, dollar, false)
		w.scanNode(n.List, kind, dollar)
		w.scanNode(n.ElseList, dot, dollar)
	case *parse.RangeNode:
		kind := w.scanPipe(n.Pipe, dot, dollar, true)
		w.scanNode(n.List, elementTaint(kind), dollar)
		w.scanNode(n.ElseList, dot, dollar)
	case *parse.TemplateNode:
		w.scanPipe(n.Pipe, dot, dollar, false)
	case *parse.TextNode, *parse.CommentNode, *parse.BreakNode, *parse.ContinueNode:
		// No pipes to record.
	default:
		// An unrecognised node may contain untracked assignments;
		// count it as a use rather than silently ignoring it.
		w.uses = true
	}
}

// scanPipe records the taint every declared variable of pipe
// receives: the pipe result's taint, or the element taint for a
// range pipe. It returns the pipe result's taint.
func (w *blockedByWalker) scanPipe(pipe *parse.PipeNode, dot, dollar taintKind, isRange bool) taintKind {
	if pipe == nil {
		return taintUnknown
	}
	result := w.pipeTaint(pipe, dot, dollar, false)
	if len(pipe.Decl) == 0 {
		return result
	}
	assigned := result
	if isRange {
		assigned = elementTaint(result)
	}
	for _, decl := range pipe.Decl {
		if len(decl.Ident) == 0 {
			continue
		}
		name := decl.Ident[0]
		w.vars[name] = unionTaint(w.vars[name], assigned)
	}
	return result
}

// elementTaint is the taint of one element of a ranged value.
func elementTaint(ranged taintKind) taintKind {
	switch ranged {
	case taintBlocked, taintNone:
		return taintNone
	case taintAny, taintRoot, taintIssue:
		return taintAny
	default:
		return taintUnknown
	}
}

// lookupVar returns the fixed-point taint of a variable name. "$"
// names the value the current template was invoked with.
func (w *blockedByWalker) lookupVar(name string, dollar taintKind) taintKind {
	if name == "$" {
		return dollar
	}
	if kind, ok := w.vars[name]; ok {
		return kind
	}
	return taintUnknown
}

// pipeTaint returns the taint of a pipeline's result. When record
// is set, the pipe is a nested (non-statement) pipeline reached as
// an argument, so its declared variables are unioned with the
// result taint here: a declaration or assignment inside
// parentheses, a condition, or an argument list binds its target
// just like a statement pipe does, and no other scan path visits
// it. Statement pipes pass false and are recorded by scanPipe.
func (w *blockedByWalker) pipeTaint(pipe *parse.PipeNode, dot, dollar taintKind, record bool) taintKind {
	if pipe == nil {
		return taintUnknown
	}
	result := taintUnknown
	for i, cmd := range pipe.Cmds {
		var input *taintKind
		if i > 0 {
			v := result
			input = &v
		}
		result = w.cmdTaint(cmd, dot, dollar, input)
	}
	if record {
		for _, decl := range pipe.Decl {
			if len(decl.Ident) == 0 {
				continue
			}
			name := decl.Ident[0]
			w.vars[name] = unionTaint(w.vars[name], result)
		}
	}
	return result
}

func (w *blockedByWalker) cmdTaint(cmd *parse.CommandNode, dot, dollar taintKind, input *taintKind) taintKind {
	if cmd == nil || len(cmd.Args) == 0 {
		return taintUnknown
	}
	if ident, ok := cmd.Args[0].(*parse.IdentifierNode); ok {
		if ident.Ident == "index" {
			return w.indexTaint(cmd.Args[1:], dot, dollar, input)
		}
		kinds := make([]taintKind, 0, len(cmd.Args))
		for _, arg := range cmd.Args[1:] {
			kinds = append(kinds, w.exprTaint(arg, dot, dollar))
		}
		return funcResultKind(kinds, input)
	}
	result := w.exprTaint(cmd.Args[0], dot, dollar)
	if len(cmd.Args) > 1 || input != nil {
		kinds := make([]taintKind, 0, len(cmd.Args))
		for _, arg := range cmd.Args {
			kinds = append(kinds, w.exprTaint(arg, dot, dollar))
		}
		return funcResultKind(kinds, input)
	}
	return result
}

// funcResultKind is the taint of a function or pipeline result: a
// tainted argument makes the result taintAny, an unknown argument
// leaves it unknown, and clean arguments leave it clean.
func funcResultKind(argKinds []taintKind, input *taintKind) taintKind {
	kinds := argKinds
	if input != nil {
		kinds = append(kinds, *input)
	}
	result := taintNone
	for _, kind := range kinds {
		switch {
		case kind.tainted():
			return taintAny
		case kind == taintUnknown:
			result = taintUnknown
		}
	}
	return result
}

func (w *blockedByWalker) indexTaint(args []parse.Node, dot, dollar taintKind, input *taintKind) taintKind {
	if len(args) == 0 {
		return taintAny
	}
	base := w.exprTaint(args[0], dot, dollar)
	keys, literal := literalKeys(args[1:])
	kind, _ := indexKind(base, keys, literal)
	if input != nil && input.tainted() {
		return taintAny
	}
	return kind
}

func literalKeys(nodes []parse.Node) (keys []string, literal []bool) {
	for _, node := range nodes {
		if s, ok := stringLiteral(node); ok {
			keys = append(keys, s)
			literal = append(literal, true)
		} else {
			keys = append(keys, "")
			literal = append(literal, false)
		}
	}
	return keys, literal
}

func (w *blockedByWalker) exprTaint(node parse.Node, dot, dollar taintKind) taintKind {
	switch n := node.(type) {
	case *parse.DotNode:
		return dot
	case *parse.VariableNode:
		kind, _ := chainKind(w.lookupVar(variableName(n), dollar), n.Ident[1:])
		return kind
	case *parse.FieldNode:
		kind, _ := chainKind(dot, n.Ident)
		return kind
	case *parse.ChainNode:
		kind, _ := chainKind(w.exprTaint(n.Node, dot, dollar), n.Field)
		return kind
	case *parse.PipeNode:
		return w.pipeTaint(n, dot, dollar, true)
	case *parse.StringNode, *parse.NumberNode, *parse.BoolNode, *parse.NilNode:
		return taintNone
	default:
		return taintAny
	}
}

// chainKind resolves a field chain against a base taint. The second
// result reports whether the chain reaches the blocker list, or
// passes through a base the walker cannot prove specific.
func chainKind(base taintKind, fields []string) (taintKind, bool) {
	if len(fields) == 0 {
		return base, false
	}
	switch base {
	case taintNone, taintBlocked:
		return taintNone, false
	case taintUnknown:
		return taintUnknown, true
	case taintAny:
		return taintAny, true
	case taintRoot:
		if fields[0] != "issue" {
			return taintNone, false
		}
		if len(fields) == 1 {
			return taintIssue, false
		}
		if fields[1] == "blocked_by" {
			return taintBlocked, true
		}
		return taintNone, false
	case taintIssue:
		if fields[0] == "blocked_by" {
			return taintBlocked, true
		}
		return taintNone, false
	default:
		return taintAny, true
	}
}

func (w *blockedByWalker) walkNode(node parse.Node, env blockedByEnv) {
	if node == nil || w.uses {
		return
	}
	switch n := node.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, child := range n.Nodes {
			w.walkNode(child, env)
			if w.uses {
				return
			}
		}
	case *parse.ActionNode:
		if n.Pipe != nil && len(n.Pipe.Decl) > 0 {
			w.evalPipe(n.Pipe, env, modeBind)
			return
		}
		w.evalPipe(n.Pipe, env, modeValue)
	case *parse.IfNode:
		mode := modeValue
		if n.Pipe != nil && len(n.Pipe.Decl) > 0 {
			mode = modeBind
		}
		w.evalPipe(n.Pipe, env, mode)
		w.walkNode(n.List, env)
		if w.uses {
			return
		}
		// The else branch keeps the outer dot.
		w.walkNode(n.ElseList, env)
	case *parse.WithNode:
		kind := w.evalPipe(n.Pipe, env, modeBind)
		w.walkNode(n.List, blockedByEnv{dot: kind, dollar: env.dollar})
		if w.uses {
			return
		}
		w.walkNode(n.ElseList, env)
	case *parse.RangeNode:
		kind := w.evalPipe(n.Pipe, env, modeBind)
		// Ranging over a tainted or unknown value uses it whole.
		if kind.tainted() || kind == taintUnknown {
			w.uses = true
			return
		}
		w.walkNode(n.List, blockedByEnv{dot: elementTaint(kind), dollar: env.dollar})
		if w.uses {
			return
		}
		w.walkNode(n.ElseList, env)
	case *parse.TemplateNode:
		w.walkTemplate(n, env)
	case *parse.TextNode, *parse.CommentNode, *parse.BreakNode, *parse.ContinueNode:
		// Text, comments and literals never count.
	default:
		w.uses = true
	}
}

func (w *blockedByWalker) walkTemplate(n *parse.TemplateNode, env blockedByEnv) {
	arg := taintUnknown
	if n.Pipe != nil {
		arg = w.evalPipe(n.Pipe, env, modeBind)
	}
	callee := w.tmpl.callee(n.Name)
	if callee == nil {
		if arg.tainted() || arg == taintUnknown {
			w.uses = true
		}
		return
	}
	key := blockedByVisit{name: n.Name, at: arg}
	if _, seen := w.visited[key]; seen {
		return
	}
	w.visited[key] = struct{}{}
	w.walkNode(callee.Root, blockedByEnv{dot: arg, dollar: arg})
}

// evalPipe evaluates a pipeline for uses and returns its result's
// taint. A tainted value counts as a use only in [modeValue];
// passing it into a later command counts in either mode, because the
// receiving command reads it as a whole value.
func (w *blockedByWalker) evalPipe(pipe *parse.PipeNode, env blockedByEnv, mode evalMode) taintKind {
	if pipe == nil {
		return taintUnknown
	}
	result := taintUnknown
	for i, cmd := range pipe.Cmds {
		if i == 0 {
			cmdMode := mode
			if len(pipe.Cmds) > 1 {
				cmdMode = modeValue
			}
			result = w.evalCommand(cmd, env, cmdMode, nil)
			continue
		}
		v := result
		result = w.evalCommand(cmd, env, modeValue, &v)
	}
	return result
}

func (w *blockedByWalker) evalCommand(cmd *parse.CommandNode, env blockedByEnv, mode evalMode, input *taintKind) taintKind {
	if cmd == nil || len(cmd.Args) == 0 {
		w.uses = true
		return taintUnknown
	}
	if input != nil && input.tainted() {
		w.uses = true
	}
	if ident, ok := cmd.Args[0].(*parse.IdentifierNode); ok {
		if ident.Ident == "index" {
			return w.evalIndex(cmd.Args[1:], env, input)
		}
		kinds := make([]taintKind, 0, len(cmd.Args)-1)
		for _, arg := range cmd.Args[1:] {
			kinds = append(kinds, w.evalExpr(arg, env, modeValue))
		}
		return funcResultKind(kinds, input)
	}
	result := w.evalExpr(cmd.Args[0], env, mode)
	if len(cmd.Args) > 1 || input != nil {
		kinds := make([]taintKind, 0, len(cmd.Args))
		kinds = append(kinds, result)
		for _, arg := range cmd.Args[1:] {
			kinds = append(kinds, w.evalExpr(arg, env, modeValue))
		}
		return funcResultKind(kinds, input)
	}
	return result
}

// evalIndex evaluates an index call for uses. Indexing a root or
// issue base is a use unless the keys provably select one specific
// field other than the blocker list.
func (w *blockedByWalker) evalIndex(args []parse.Node, env blockedByEnv, input *taintKind) taintKind {
	if len(args) == 0 {
		w.uses = true
		return taintAny
	}
	base := w.evalExpr(args[0], env, modeBind)
	for _, arg := range args[1:] {
		w.evalExpr(arg, env, modeValue)
	}
	keys, literal := literalKeys(args[1:])
	kind, hit := indexKind(base, keys, literal)
	if input != nil && input.tainted() {
		kind = taintAny
	}
	if hit {
		w.uses = true
	}
	return kind
}

// indexKind applies the index rules to one base taint. The second
// result reports whether the call is a use.
func indexKind(base taintKind, keys []string, literal []bool) (taintKind, bool) {
	switch base {
	case taintNone, taintBlocked:
		return taintNone, false
	case taintAny:
		return taintAny, true
	case taintUnknown:
		return taintUnknown, true
	case taintIssue:
		if len(keys) == 1 && literal[0] {
			if keys[0] == "blocked_by" {
				return taintBlocked, true
			}
			return taintNone, false
		}
		if len(keys) > 1 && literal[0] && keys[0] != "blocked_by" {
			return taintNone, false
		}
		if len(keys) > 0 && literal[0] && keys[0] == "blocked_by" {
			return taintBlocked, true
		}
		return taintAny, true
	case taintRoot:
		if len(keys) == 0 {
			return taintAny, true
		}
		if !literal[0] {
			return taintAny, true
		}
		if keys[0] != "issue" {
			return taintNone, false
		}
		if len(keys) == 1 {
			// Selecting the whole issue map uses it.
			return taintIssue, true
		}
		if !literal[1] {
			return taintAny, true
		}
		if keys[1] == "blocked_by" {
			return taintBlocked, true
		}
		return taintNone, false
	default:
		return taintAny, true
	}
}

func stringLiteral(node parse.Node) (string, bool) {
	s, ok := node.(*parse.StringNode)
	if !ok {
		return "", false
	}
	if unquoted, err := strconv.Unquote(s.Text); err == nil {
		return unquoted, true
	}
	return strings.Trim(s.Text, "\"`"), true
}

// evalExpr evaluates one argument expression for uses and returns
// its taint. In [modeValue] a tainted result is a whole value use;
// a field chain that reaches the blocker list is a use in either
// mode.
func (w *blockedByWalker) evalExpr(node parse.Node, env blockedByEnv, mode evalMode) taintKind {
	switch n := node.(type) {
	case *parse.DotNode:
		w.wholeValue(env.dot, mode)
		return env.dot
	case *parse.VariableNode:
		kind, hit := chainKind(w.lookupVar(variableName(n), env.dollar), n.Ident[1:])
		if hit {
			w.uses = true
		}
		w.wholeValue(kind, mode)
		return kind
	case *parse.FieldNode:
		kind, hit := chainKind(env.dot, n.Ident)
		if hit {
			w.uses = true
		}
		w.wholeValue(kind, mode)
		return kind
	case *parse.ChainNode:
		base := w.evalExpr(n.Node, env, modeBind)
		kind, hit := chainKind(base, n.Field)
		if hit {
			w.uses = true
		}
		w.wholeValue(kind, mode)
		return kind
	case *parse.PipeNode:
		return w.evalPipe(n, env, mode)
	case *parse.StringNode, *parse.NumberNode, *parse.BoolNode, *parse.NilNode:
		return taintNone
	default:
		w.uses = true
		return taintAny
	}
}

func (w *blockedByWalker) wholeValue(kind taintKind, mode evalMode) {
	if mode == modeValue && kind.tainted() {
		w.uses = true
	}
}

func variableName(n *parse.VariableNode) string {
	if len(n.Ident) == 0 {
		return ""
	}
	return n.Ident[0]
}
