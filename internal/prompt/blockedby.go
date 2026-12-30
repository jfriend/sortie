package prompt

import (
	"maps"
	"strconv"
	"strings"
	"text/template/parse"
)

// provenance tracks what a template value may be: the render data map,
// the issue map within it, a known value that is neither, or a value
// the walker cannot prove anything about. It is a may-be set: branch
// merges union the provenances a value can reach along different
// paths, so a singleton is the common case and a wider set means the
// value may be any of its members.
type provenance uint8

const (
	provRoot provenance = 1 << iota
	provIssue
	provOther
	provUnknown
)

// blockedByEnv is the provenance environment of one template scope: the
// provenance of dot and of every declared variable in scope. "$" names
// the root value of the template being analysed.
type blockedByEnv struct {
	dot  provenance
	vars map[string]provenance
}

func (e *blockedByEnv) clone() *blockedByEnv {
	vars := make(map[string]provenance, len(e.vars))
	maps.Copy(vars, e.vars)
	return &blockedByEnv{dot: e.dot, vars: vars}
}

func (e *blockedByEnv) lookup(name string) provenance {
	if e == nil {
		return provUnknown
	}
	if p, ok := e.vars[name]; ok {
		return p
	}
	return provUnknown
}

// narrowBinding applies the binding rule for a declaration or
// assignment: only a root or issue value keeps its provenance, every
// other expression binds unknown.
func narrowBinding(p provenance) provenance {
	if p == provRoot || p == provIssue {
		return p
	}
	return provUnknown
}

// evalMode says whether a bare root or issue value in the evaluated
// expression counts as a use. Binding contexts (a declaration
// right-hand side, a with pipeline, a template call argument) only
// bind the value, so they do not count it.
type evalMode int

const (
	modeValue evalMode = iota
	modeBind
)

// blockedByWalker decides whether a template uses the issue's blocker
// list. It follows field chains, variable aliases, whole-value uses
// and template calls, erring toward a use whenever it meets a value
// or node it cannot prove specific: an unnecessary blocker read is
// acceptable, a missed one is not, because the prompt would render
// an unresolved list as empty.
type blockedByWalker struct {
	tmpl    *Template
	uses    bool
	visited map[blockedByVisit]struct{}
}

type blockedByVisit struct {
	name string
	at   provenance
}

// computeUsesBlockedBy walks the template's own tree and every define
// block it reaches, and reports whether any of them uses the blocker
// list under the provenances the walk reaches.
func (t *Template) computeUsesBlockedBy() bool {
	tree := t.Tree()
	if tree == nil || tree.Root == nil {
		return true
	}
	w := &blockedByWalker{tmpl: t, visited: make(map[blockedByVisit]struct{})}
	env := &blockedByEnv{dot: provRoot, vars: map[string]provenance{"$": provRoot}}
	w.walkNode(tree.Root, env)
	return w.uses
}

func (w *blockedByWalker) walkNode(node parse.Node, env *blockedByEnv) {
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
		w.walkAction(n, env)
	case *parse.IfNode:
		w.walkIf(n, env)
	case *parse.WithNode:
		w.walkWith(n, env)
	case *parse.RangeNode:
		w.walkRange(n, env)
	case *parse.TemplateNode:
		w.walkTemplate(n, env)
	case *parse.TextNode, *parse.CommentNode, *parse.BreakNode, *parse.ContinueNode:
		// Text, comments and literals never count.
	default:
		w.uses = true
	}
}

func (w *blockedByWalker) walkAction(n *parse.ActionNode, env *blockedByEnv) {
	if n.Pipe != nil && len(n.Pipe.Decl) > 0 {
		prov := w.evalPipe(n.Pipe, env, modeBind)
		w.bindDecls(n.Pipe, prov, env)
		return
	}
	w.evalPipe(n.Pipe, env, modeValue)
}

// mergeBranchVars folds a branch body's result back into the outer
// environment: every variable that existed before the branch keeps
// the union of its pre-branch provenance and the provenance the
// branch left it with. A declaration inside the branch does not
// escape, but a reassignment to a pre-existing variable does persist
// after the branch at render time, so it must persist here too.
func mergeBranchVars(outer, pre, branch *blockedByEnv) {
	for name := range pre.vars {
		merged := outer.vars[name]
		if v, ok := branch.vars[name]; ok {
			merged |= v
		}
		outer.vars[name] = merged
	}
}

func (w *blockedByWalker) walkIf(n *parse.IfNode, env *blockedByEnv) {
	pre := env.clone()
	branch := env.clone()
	mode := modeValue
	if n.Pipe != nil && len(n.Pipe.Decl) > 0 {
		mode = modeBind
	}
	prov := w.evalPipe(n.Pipe, branch, mode)
	if n.Pipe != nil {
		w.bindDecls(n.Pipe, prov, branch)
	}
	w.walkNode(n.List, branch)
	if w.uses {
		return
	}
	mergeBranchVars(env, pre, branch)
	// The else branch keeps the outer dot and starts from the
	// pre-branch environment.
	els := pre.clone()
	if n.Pipe != nil {
		w.bindDecls(n.Pipe, prov, els)
	}
	w.walkNode(n.ElseList, els)
	if w.uses {
		return
	}
	mergeBranchVars(env, pre, els)
}

func (w *blockedByWalker) walkWith(n *parse.WithNode, env *blockedByEnv) {
	pre := env.clone()
	prov := w.evalPipe(n.Pipe, env, modeBind)
	body := env.clone()
	body.dot = prov
	if n.Pipe != nil {
		w.bindDecls(n.Pipe, prov, body)
	}
	w.walkNode(n.List, body)
	if w.uses {
		return
	}
	mergeBranchVars(env, pre, body)
	els := pre.clone()
	if n.Pipe != nil {
		w.bindDecls(n.Pipe, prov, els)
	}
	w.walkNode(n.ElseList, els)
	if w.uses {
		return
	}
	mergeBranchVars(env, pre, els)
}

func (w *blockedByWalker) walkRange(n *parse.RangeNode, env *blockedByEnv) {
	prov := w.evalPipe(n.Pipe, env, modeBind)
	// Ranging over a value that may be the root, the issue, or
	// unknown uses it as a whole.
	if prov&(provRoot|provIssue|provUnknown) != 0 {
		w.uses = true
		return
	}
	pre := env.clone()
	bindRangeVars := func(body *blockedByEnv) {
		body.dot = provOther
		if n.Pipe != nil {
			for _, decl := range n.Pipe.Decl {
				if len(decl.Ident) > 0 {
					body.vars[decl.Ident[0]] = provOther
				}
			}
		}
	}
	body := env.clone()
	bindRangeVars(body)
	w.walkNode(n.List, body)
	if w.uses {
		return
	}
	// A reassignment late in the body is visible to earlier text on
	// the next iteration, so walk the body a second time starting
	// from the first pass's merged environment.
	second := env.clone()
	mergeBranchVars(second, pre, body)
	bindRangeVars(second)
	w.walkNode(n.List, second)
	if w.uses {
		return
	}
	mergeBranchVars(env, pre, body)
	mergeBranchVars(env, pre, second)
	els := pre.clone()
	w.walkNode(n.ElseList, els)
	if w.uses {
		return
	}
	mergeBranchVars(env, pre, els)
}

func (w *blockedByWalker) walkTemplate(n *parse.TemplateNode, env *blockedByEnv) {
	arg := provUnknown
	if n.Pipe != nil {
		arg = w.evalPipe(n.Pipe, env, modeBind)
	}
	callee := w.tmpl.callee(n.Name)
	if callee == nil {
		if arg&(provRoot|provIssue|provUnknown) != 0 {
			w.uses = true
		}
		return
	}
	key := blockedByVisit{name: n.Name, at: arg}
	if _, seen := w.visited[key]; seen {
		return
	}
	w.visited[key] = struct{}{}
	calleeEnv := &blockedByEnv{dot: arg, vars: map[string]provenance{"$": arg}}
	w.walkNode(callee.Root, calleeEnv)
}

// bindDecls records the provenance a pipe's declared variables receive
// from its result: the narrowed value provenance for a declaration or
// reassignment alike.
func (w *blockedByWalker) bindDecls(pipe *parse.PipeNode, prov provenance, env *blockedByEnv) {
	for _, decl := range pipe.Decl {
		if len(decl.Ident) == 0 {
			continue
		}
		env.vars[decl.Ident[0]] = narrowBinding(prov)
	}
}

// evalPipe evaluates a pipeline and returns the provenance of its
// result. A bare root or issue value counts as a use only in
// [modeValue]; passing it into a later command counts in either mode,
// because the receiving command reads it as a whole value.
func (w *blockedByWalker) evalPipe(pipe *parse.PipeNode, env *blockedByEnv, mode evalMode) provenance {
	if pipe == nil {
		return provUnknown
	}
	result := provUnknown
	for i, cmd := range pipe.Cmds {
		if i == 0 {
			cmdMode := mode
			if len(pipe.Cmds) > 1 {
				cmdMode = modeValue
			}
			result = w.evalCommand(cmd, env, cmdMode, nil)
			continue
		}
		result = w.evalCommand(cmd, env, modeValue, &result)
	}
	return result
}

// evalCommand evaluates one command. pipelineInput, when set, is the
// provenance the previous command's result arrives with as the last
// argument of this command.
func (w *blockedByWalker) evalCommand(cmd *parse.CommandNode, env *blockedByEnv, mode evalMode, pipelineInput *provenance) provenance {
	if cmd == nil || len(cmd.Args) == 0 {
		w.uses = true
		return provUnknown
	}
	if pipelineInput != nil && *pipelineInput&(provRoot|provIssue) != 0 {
		w.uses = true
	}
	if ident, ok := cmd.Args[0].(*parse.IdentifierNode); ok {
		if ident.Ident == "index" {
			return w.evalIndex(cmd.Args[1:], env)
		}
		for _, arg := range cmd.Args[1:] {
			w.evalExpr(arg, env, modeValue)
		}
		return provUnknown
	}
	result := w.evalExpr(cmd.Args[0], env, mode)
	for _, arg := range cmd.Args[1:] {
		w.evalExpr(arg, env, modeValue)
	}
	if len(cmd.Args) > 1 {
		return provUnknown
	}
	return result
}

// evalIndex evaluates an index call. Indexing a root or issue base is
// a use unless the keys provably select one specific field other
// than the blocker list.
func (w *blockedByWalker) evalIndex(args []parse.Node, env *blockedByEnv) provenance {
	if len(args) == 0 {
		w.uses = true
		return provUnknown
	}
	base := w.evalExpr(args[0], env, modeBind)
	keys := make([]string, 0, len(args)-1)
	literal := make([]bool, 0, len(args)-1)
	for _, arg := range args[1:] {
		w.evalExpr(arg, env, modeValue)
		if s, ok := stringLiteral(arg); ok {
			keys = append(keys, s)
			literal = append(literal, true)
		} else {
			keys = append(keys, "")
			literal = append(literal, false)
		}
	}
	// Resolve each member of a may-be base set on its own and union
	// the results; the call is a use when it is one under any member.
	var result provenance
	hit := false
	for _, single := range []provenance{provRoot, provIssue, provOther, provUnknown} {
		if base&single == 0 {
			continue
		}
		one, oneHit := evalIndexOne(single, keys, literal)
		result |= one
		hit = hit || oneHit
	}
	if base == 0 {
		w.uses = true
		return provUnknown
	}
	if hit {
		w.uses = true
	}
	return result
}

// evalIndexOne applies the index rules to one singleton base
// provenance. The second result reports whether the call is a use.
func evalIndexOne(base provenance, keys []string, literal []bool) (provenance, bool) {
	switch base {
	case provOther:
		return provOther, false
	case provIssue:
		if len(keys) == 1 && literal[0] {
			if keys[0] == "blocked_by" {
				return provOther, true
			}
			return provOther, false
		}
		if len(keys) > 1 && literal[0] && keys[0] != "blocked_by" {
			return provOther, false
		}
		if len(keys) > 0 && literal[0] && keys[0] == "blocked_by" {
			return provOther, true
		}
		return provUnknown, true
	case provRoot:
		if len(keys) == 0 {
			return provUnknown, true
		}
		if !literal[0] {
			return provUnknown, true
		}
		if keys[0] != "issue" {
			return provOther, false
		}
		if len(keys) == 1 {
			// Selecting the whole issue map uses it.
			return provIssue, true
		}
		if !literal[1] {
			return provUnknown, true
		}
		if keys[1] == "blocked_by" {
			return provOther, true
		}
		return provOther, false
	default:
		// Indexing an unknown base cannot be proven specific.
		return provUnknown, true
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

// evalExpr evaluates one argument expression and returns its
// provenance. In [modeValue] a bare root or issue result is a whole
// value use; a field chain that reaches the blocker list is a use in
// either mode.
func (w *blockedByWalker) evalExpr(node parse.Node, env *blockedByEnv, mode evalMode) provenance {
	switch n := node.(type) {
	case *parse.DotNode:
		w.wholeValue(env.dot, mode)
		return env.dot
	case *parse.VariableNode:
		base := env.lookup(variableName(n))
		prov, hit := applyFieldChain(base, n.Ident[1:])
		if hit {
			w.uses = true
		}
		w.wholeValue(prov, mode)
		return prov
	case *parse.FieldNode:
		prov, hit := applyFieldChain(env.dot, n.Ident)
		if hit {
			w.uses = true
		}
		w.wholeValue(prov, mode)
		return prov
	case *parse.ChainNode:
		base := w.evalExpr(n.Node, env, modeBind)
		prov, hit := applyFieldChain(base, n.Field)
		if hit {
			w.uses = true
		}
		w.wholeValue(prov, mode)
		return prov
	case *parse.PipeNode:
		return w.evalPipe(n, env, mode)
	case *parse.StringNode, *parse.NumberNode, *parse.BoolNode, *parse.NilNode:
		return provOther
	default:
		w.uses = true
		return provUnknown
	}
}

func (w *blockedByWalker) wholeValue(prov provenance, mode evalMode) {
	if mode == modeValue && prov&(provRoot|provIssue) != 0 {
		w.uses = true
	}
}

func variableName(n *parse.VariableNode) string {
	if len(n.Ident) == 0 {
		return ""
	}
	return n.Ident[0]
}

// applyFieldChain resolves a field chain against the provenance of
// its base, resolving each member of a may-be set on its own and
// unioning the results. The second result reports whether the
// chain reaches the blocker list under any member, or through a
// member the walker cannot prove specific.
func applyFieldChain(base provenance, fields []string) (provenance, bool) {
	if len(fields) == 0 {
		return base, false
	}
	var result provenance
	hit := false
	for _, single := range []provenance{provRoot, provIssue, provOther, provUnknown} {
		if base&single == 0 {
			continue
		}
		one, oneHit := applyFieldChainOne(single, fields)
		result |= one
		hit = hit || oneHit
	}
	if base == 0 {
		return provUnknown, true
	}
	return result, hit
}

func applyFieldChainOne(base provenance, fields []string) (provenance, bool) {
	switch base {
	case provUnknown:
		return provUnknown, true
	case provOther:
		return provOther, false
	case provRoot:
		if fields[0] != "issue" {
			return provOther, false
		}
		if len(fields) == 1 {
			return provIssue, false
		}
		if fields[1] == "blocked_by" {
			return provOther, true
		}
		return provOther, false
	case provIssue:
		if fields[0] == "blocked_by" {
			return provOther, true
		}
		return provOther, false
	default:
		return provUnknown, true
	}
}
