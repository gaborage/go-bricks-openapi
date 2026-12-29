package analyzer

import (
	"go/ast"
	"go/token"
)

// binding is one name declared in a lexical block. A binding shadows any
// outer binding of the same name from `from` onward, whether or not it carries
// a resolvable string value: a local `const n = 42`, a `var p = compute()` and
// a `p := f()` all hide a package-level constant of that name, so resolution
// must stop at them rather than fall through to the outer value.
type binding struct {
	value string
	// ok reports whether the binding has a resolvable string-constant value.
	ok bool
	// from is the position the name enters scope: the end of its declaration.
	// Go scopes a block-level declaration from there to the end of the block,
	// so a registration written above the declaration must not see it.
	from token.Pos
}

// constScopes is the lexical chain of block-level bindings in effect at a point
// in a walked function body: outermost first, innermost last. The package-level
// constant map (routeWalker.constants) is the implicit outermost scope and
// is consulted only when no local binding of the name is visible.
//
// A chain is treated as a value: push copies rather than appending in place, so
// two sibling blocks pushed onto the same parent never see each other's
// bindings.
type constScopes []map[string]binding

// resolve reports the innermost binding of name that is in scope at position
// at. found is false when no local block binds the name at that point, which is
// the only case where the caller may fall back to the package-level map.
func (s constScopes) resolve(name string, at token.Pos) (b binding, found bool) {
	for i := len(s) - 1; i >= 0; i-- {
		if candidate, ok := s[i][name]; ok && candidate.from <= at {
			return candidate, true
		}
	}
	return binding{}, false
}

// hidden returns the declarations of name that the innermost one visible at
// position at hides, innermost first, as the positions they enter scope at,
// followed by token.NoPos for the package level. It is empty when no block
// declares name at that point, since nothing is then hidden.
func (s constScopes) hidden(name string, at token.Pos) []token.Pos {
	var froms []token.Pos
	for i := len(s) - 1; i >= 0; i-- {
		if b, ok := s[i][name]; ok && b.from <= at {
			froms = append(froms, b.from)
		}
	}
	if len(froms) == 0 {
		return nil
	}
	return append(froms[1:], token.NoPos)
}

// push returns the chain extended by one scope. An empty scope is a no-op, and
// the copy is exact-capacity so a later push by a sibling cannot overwrite this
// chain's tail.
func (s constScopes) push(scope map[string]binding) constScopes {
	if len(scope) == 0 {
		return s
	}
	extended := make(constScopes, len(s), len(s)+1)
	copy(extended, s)
	return append(extended, scope)
}

// scopeVisitor walks a function body maintaining the lexical binding chain in
// effect at each node and hands every node to visit with that chain.
type scopeVisitor struct {
	scopes constScopes
	visit  func(ast.Node, constScopes)
	blocks functionBlocks
}

// walkScoped walks body, invoking visit for every node with the binding chain
// in effect there. outer is the enclosing function signature's scope, in effect
// for the whole body.
func walkScoped(body *ast.BlockStmt, outer map[string]binding, visit func(ast.Node, constScopes)) {
	if body == nil {
		return
	}
	ast.Walk(&scopeVisitor{scopes: constScopes(nil).push(outer), visit: visit, blocks: newFunctionBlocks(body, outer)}, body)
}

// Visit implements ast.Visitor. A scope-introducing node is handed to visit
// with its own scope already pushed, and descending into it returns a child
// visitor holding the extended chain — which is what keeps a sibling block from
// seeing this block's bindings.
func (v *scopeVisitor) Visit(n ast.Node) ast.Visitor {
	if n == nil {
		return nil
	}
	scope, introduces := v.blocks.scopeOf(n)
	if !introduces || len(scope) == 0 {
		v.visit(n, v.scopes)
		return v
	}
	child := &scopeVisitor{scopes: v.scopes.push(scope), visit: v.visit, blocks: v.blocks}
	child.visit(n, child.scopes)
	return child
}

// functionBlocks maps each function body of one walk — the walked body and
// every function literal's — to the names its signature declares. Go places a
// function's receiver, parameters and named results in the same block as the
// body's top-level declarations, so a `:=` naming one of them
// (`n, r := 1, f(r)`) assigns it rather than declaring a new variable: the
// body's own scope must leave such a name to the signature.
type functionBlocks map[*ast.BlockStmt]map[string]binding

// newFunctionBlocks starts the index for a walk of body, whose signature
// declares outer.
func newFunctionBlocks(body *ast.BlockStmt, outer map[string]binding) functionBlocks {
	return functionBlocks{body: outer}
}

// scopeOf is scopeBindings for a node of the walk, minus the names a function
// body's signature already declares. A function literal records its body's
// signature as it is reached, so nodes must arrive in walk order.
func (f functionBlocks) scopeOf(n ast.Node) (map[string]binding, bool) {
	scope, introduces := scopeBindings(n)
	switch node := n.(type) {
	case *ast.FuncLit:
		f[node.Body] = scope
	case *ast.BlockStmt:
		for name := range f[node] {
			delete(scope, name)
		}
	}
	return scope, introduces
}

// scopeBindings returns the names a node binds in the lexical scope it
// introduces, and whether it introduces one at all. Blocks are the obvious
// case; the bodies of `switch`/`select` clauses are implicit blocks, and the
// init clause of an `if`/`for`/`switch` (and a `range` clause's key/value)
// binds into an implicit block wrapping the whole statement.
func scopeBindings(n ast.Node) (map[string]binding, bool) {
	switch node := n.(type) {
	case *ast.BlockStmt:
		return stmtBindings(node.List), true
	case *ast.CaseClause:
		return stmtBindings(node.Body), true
	case *ast.CommClause:
		// A receive clause's `v := <-ch` declares v for the clause body only.
		return stmtBindings(append([]ast.Stmt{node.Comm}, node.Body...)), true
	case *ast.IfStmt:
		return stmtBindings([]ast.Stmt{node.Init}), true
	case *ast.ForStmt:
		return stmtBindings([]ast.Stmt{node.Init}), true
	case *ast.SwitchStmt:
		return stmtBindings([]ast.Stmt{node.Init}), true
	case *ast.TypeSwitchStmt:
		return stmtBindings([]ast.Stmt{node.Init, node.Assign}), true
	case *ast.RangeStmt:
		return rangeBindings(node), true
	case *ast.FuncLit:
		return funcTypeBindings(node.Type, "", node.Body.Pos()), true
	}
	return nil, false
}

// funcTypeBindings records the names a function signature binds — its
// parameters, its named results and its receiver — as shadow-only bindings in
// scope for the whole body. None can hold a constant, so they exist only to
// stop resolution falling through to a package-level constant of the same name.
func funcTypeBindings(sig *ast.FuncType, recvVar string, from token.Pos) map[string]binding {
	scope := map[string]binding{}
	if recvVar != "" && recvVar != "_" {
		scope[recvVar] = binding{from: from}
	}
	if sig != nil {
		bindFieldNames(scope, sig.Params, from)
		bindFieldNames(scope, sig.Results, from)
	}
	return scope
}

// bindFieldNames records every named field in a parameter or result list.
func bindFieldNames(scope map[string]binding, list *ast.FieldList, from token.Pos) {
	if list == nil {
		return
	}
	for _, field := range list.List {
		for _, name := range field.Names {
			bind(scope, name, binding{from: from})
		}
	}
}

// rangeBindings records the key/value names a `for ... := range` clause binds.
// They never hold a resolvable constant, so they exist only to shadow.
func rangeBindings(node *ast.RangeStmt) map[string]binding {
	scope := map[string]binding{}
	if node.Tok != token.DEFINE {
		return scope
	}
	for _, expr := range []ast.Expr{node.Key, node.Value} {
		bindIdent(scope, expr, node.Body.Pos())
	}
	return scope
}

// stmtBindings collects the names a statement list binds in its own scope.
// Nested blocks are excluded — each forms its own scope. A `const` bound to a
// string literal is the only resolvable shape; every other declaration is
// recorded as an unresolvable binding so it still shadows.
func stmtBindings(stmts []ast.Stmt) map[string]binding {
	scope := map[string]binding{}
	for _, stmt := range stmts {
		switch typed := stmt.(type) {
		case *ast.DeclStmt:
			bindDecl(scope, typed)
		case *ast.AssignStmt:
			bindShortDecl(scope, typed)
		}
	}
	return scope
}

// bindDecl records a `const`, `var` or `type` declaration statement's names. A
// type holds no constant, so its binding exists only to shadow; Go scopes it
// from its own name on.
func bindDecl(scope map[string]binding, stmt *ast.DeclStmt) {
	decl, ok := stmt.Decl.(*ast.GenDecl)
	if !ok {
		return
	}
	for _, spec := range decl.Specs {
		if ts, isType := spec.(*ast.TypeSpec); isType {
			bind(scope, ts.Name, binding{from: ts.Name.End()})
			continue
		}
		bindValueSpec(scope, spec, decl.Tok == token.CONST)
	}
}

// bindShortDecl records the names a `:=` statement binds. A name the block
// already declares is not redeclared — Go assigns to the existing variable —
// so its first binding, and the position it entered scope at, stands; a use
// between the two statements still resolves to that local.
func bindShortDecl(scope map[string]binding, stmt *ast.AssignStmt) {
	if stmt.Tok != token.DEFINE {
		return
	}
	for _, lhs := range stmt.Lhs {
		if ident, ok := lhs.(*ast.Ident); ok {
			if _, declared := scope[ident.Name]; !declared {
				bind(scope, ident, binding{from: stmt.End()})
			}
		}
	}
}

// bindValueSpec records one const/var spec's names, carrying a string value
// only for a constant initialized by a string literal. The declared type is
// ignored on purpose, so a typed constant (`const p Path = "/x"`) resolves like
// an untyped one.
func bindValueSpec(scope map[string]binding, spec ast.Spec, isConst bool) {
	valueSpec, ok := spec.(*ast.ValueSpec)
	if !ok {
		return
	}
	for i, name := range valueSpec.Names {
		b := binding{from: valueSpec.End()}
		if isConst && i < len(valueSpec.Values) {
			b.value, b.ok = stringLiteralValue(valueSpec.Values[i])
		}
		bind(scope, name, b)
	}
}

// bindIdent records an identifier as an unresolvable (shadow-only) binding.
func bindIdent(scope map[string]binding, expr ast.Expr, from token.Pos) {
	if ident, ok := expr.(*ast.Ident); ok {
		bind(scope, ident, binding{from: from})
	}
}

// bind records one name, skipping the blank identifier.
func bind(scope map[string]binding, name *ast.Ident, b binding) {
	if name == nil || name.Name == "_" {
		return
	}
	scope[name.Name] = b
}

// collectConstStrings records every name in a const spec bound to a string
// literal. Used for the package-level constant map, whose entries are in scope
// everywhere in the package and so need no position.
func collectConstStrings(spec ast.Spec, into map[string]string) {
	valueSpec, ok := spec.(*ast.ValueSpec)
	if !ok {
		return
	}
	for i, name := range valueSpec.Names {
		if i >= len(valueSpec.Values) {
			continue
		}
		if value, ok := stringLiteralValue(valueSpec.Values[i]); ok {
			into[name.Name] = value
		}
	}
}

// stringLiteralValue returns the value of a string-literal expression. The bool
// result — not an empty return value — reports whether the expression was a
// string literal at all: `const prefix = ""` is a legitimate, resolvable empty
// prefix, and conflating it with "not a string" would drop every route built
// on it.
func stringLiteralValue(expr ast.Expr) (string, bool) {
	if lit, ok := expr.(*ast.BasicLit); ok && lit.Kind == token.STRING {
		return unquoteLiteral(lit.Value), true
	}
	return "", false
}

// shadowRange is the source span one local declaration shadows a name over:
// from the position the name enters scope to the end of the block that
// declares it.
type shadowRange struct{ from, to token.Pos }

// shadowIndex records every name one function body declares locally, with the
// spans those declarations cover. It answers one question: at this position,
// does this identifier still name the imported package, or a local that hides
// it?
//
// Package qualifiers are matched by spelling — `server.NewNotFoundError(...)`
// is recognized because the file imports go-bricks/server as `server` — so a
// body that declares `server := newFake()` (or takes a parameter named `http`)
// would otherwise have its calls read as framework calls. A shadowed qualifier
// resolves to nothing, and each caller falls back to its own default.
//
// The spans come from scopeBindings, the same block model constant resolution
// uses, so a declaration in a sibling block shadows nothing here either.
type shadowIndex map[string][]shadowRange

// newShadowIndex indexes one function declaration: its signature (receiver,
// parameters, named results) over the whole body, plus every block-level
// declaration inside it over that block.
func newShadowIndex(funcDecl *ast.FuncDecl) shadowIndex {
	if funcDecl == nil || funcDecl.Body == nil {
		return nil
	}
	idx := shadowIndex{}
	idx.add(funcTypeBindings(funcDecl.Type, receiverVarName(funcDecl.Recv), funcDecl.Body.Pos()), funcDecl.Body.End())
	ast.Inspect(funcDecl.Body, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if scope, introduces := scopeBindings(n); introduces {
			idx.add(scope, n.End())
		}
		return true
	})
	return idx
}

// add records one scope's bindings as spans ending at to.
func (s shadowIndex) add(scope map[string]binding, to token.Pos) {
	for name, b := range scope {
		s[name] = append(s[name], shadowRange{from: b.from, to: to})
	}
}

// shadows reports whether a local declaration of name is in scope at position
// at. A declaration written after that point shadows nothing there, matching
// Go's own scoping.
func (s shadowIndex) shadows(name string, at token.Pos) bool {
	return s.inScope(name, at) > 0
}

// inScope counts the local declarations of name in scope at position at. The
// innermost hides the others.
func (s shadowIndex) inScope(name string, at token.Pos) int {
	n := 0
	for _, r := range s[name] {
		if r.from <= at && at <= r.to {
			n++
		}
	}
	return n
}
