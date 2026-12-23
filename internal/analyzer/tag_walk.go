package analyzer

import (
	"fmt"
	"go/ast"
	"go/types"
	"maps"
	"slices"
	"strings"

	"github.com/gaborage/go-bricks-openapi/internal/models"
)

// Parameter tags go-bricks refuses (issue 147). From v0.73.0 go-bricks reads
// every param, query and header tag a request type reaches when it registers
// the route (checkBindingTags; ADR-173) and refuses to start the service on
// one it would never bind: only a top-level field, or one promoted from an
// embed, is a parameter. tagWalk follows a request struct's declarations as
// checkBindingTags follows its reflect.Type, and raises one warning per
// refused field, so --strict fails on it. A type the analyzer cannot read is
// not walked, so its tags raise nothing.

// The binding warnings name the field, its position, the parameter's source
// and name, its type as written, and why go-bricks cannot bind it. Before
// v0.73.0 a top-level exported field was bound, and failed on each request
// that sent it; any other was bound by echo's own binder on some requests (a
// value embed's or nested struct's query parameter on a GET sent as
// application/json, for example) or on none. A field declared outside the request type is named by its Go path
// from that type, which is named too.
const (
	bindingWarningTail = " at %s is the %s parameter %q of type %s, which go-bricks cannot bind (%s), " +
		"so go-bricks v0.73.0+ refuses to start the service, and earlier versions "
	unbindableParamWarning = "field %s" + bindingWarningTail + "answer 400 to a request that sends it"
	ignoredParamWarning    = "field %s" + bindingWarningTail + "bind it on some requests at most"
	reachedParamWarning    = "field %s of request type %s" + bindingWarningTail + "bind it on some requests at most"
)

// tagWalk is one request type's walk.
type tagWalk struct {
	a *ProjectAnalyzer
	// request is the request type as warnings show it.
	request string
	// promoted counts, by Go name, the fields at the shallowest embed depth
	// that declares the name: Go promotes a field only when it is the one.
	promoted map[string]shallowest
	// open holds the embedded structs on the current path, breaking a cycle.
	open map[string]bool
	// nested holds the structs walked below a named field, where the verdict
	// depends on the struct alone.
	nested map[string]bool
}

// shallowest is the least embed depth a name is declared at, and how many
// fields declare it there.
type shallowest struct {
	depth, count int
}

// tagPosition is where a struct's fields sit in the request type.
type tagPosition struct {
	path   []string // the Go path to the struct, an element hop spelled "[]"
	depth  int      // how many embeds were crossed
	nested bool     // below a named field or an element hop
	sealed bool     // an embedded pointer to an unexported type was crossed
}

// warnUnbindableSite raises the binding warning for every parameter tag
// go-bricks refuses in the request struct declared at site, a named struct or
// an anonymous request's literal, before its fields are extracted
// (warnUnbindableParams). request is the request type as warnings show it.
func (a *ProjectAnalyzer) warnUnbindableSite(site structSite, request string) {
	w := &tagWalk{a: a, request: request, promoted: map[string]shallowest{}, open: map[string]bool{}, nested: map[string]bool{}}
	w.countNames(site, 0)
	w.walk(site, tagPosition{})
}

// countNames fills promoted with the names the struct at site declares at
// embed depth depth, and those its embeds do below it.
func (w *tagWalk) countNames(site structSite, depth int) {
	w.within(site, func(field *ast.Field) {
		for _, name := range goFieldNames(field) {
			switch s, seen := w.promoted[name]; {
			case !seen || depth < s.depth:
				w.promoted[name] = shallowest{depth: depth, count: 1}
			case depth == s.depth:
				w.promoted[name] = shallowest{depth: depth, count: s.count + 1}
			}
		}
		if len(field.Names) > 0 {
			return
		}
		if inner, ok := w.structOf(field.Type, site); ok && !inner.viaElem {
			w.countNames(inner.site, depth+1)
		}
	})
}

// within calls fn on each field of the struct at site, unless that struct is
// already open on the current path.
func (w *tagWalk) within(site structSite, fn func(field *ast.Field)) {
	key := w.key(site)
	if site.st.Fields == nil || w.open[key] {
		return
	}
	w.open[key] = true
	defer delete(w.open, key)
	for _, field := range site.st.Fields.List {
		fn(field)
	}
}

// walk judges the tagged fields of the struct at site, at position at, and
// those of every struct its fields lead to.
func (w *tagWalk) walk(site structSite, at tagPosition) {
	if at.nested {
		key := w.key(site)
		if w.nested[key] {
			return
		}
		w.nested[key] = true
		for _, field := range site.st.Fields.List {
			w.walkField(field, site, at)
		}
		return
	}
	w.within(site, func(field *ast.Field) { w.walkField(field, site, at) })
}

// walkField judges one field of the struct at site and walks the struct it
// leads to.
func (w *tagWalk) walkField(field *ast.Field, site structSite, at tagPosition) {
	w.judge(field, site, at)
	inner, ok := w.structOf(field.Type, site)
	names := goFieldNames(field)
	if !ok || inner.site.st.Fields == nil || len(names) == 0 {
		return
	}
	embedded := field.Names == nil
	next := tagPosition{
		path:   append(slices.Clone(at.path), names[0]),
		depth:  at.depth + 1,
		nested: at.nested || inner.viaElem || !embedded,
		sealed: at.sealed || embedded && inner.pointer && !ast.IsExported(names[0]),
	}
	if inner.viaElem {
		next.path[len(next.path)-1] += "[]"
	}
	w.walk(inner.site, next)
}

// judge raises the binding warning for field, declared by the struct at site,
// when it has a parameter tag go-bricks refuses. A declaration of several
// names is one field here and gets one warning, naming the first refused.
func (w *tagWalk) judge(field *ast.Field, site structSite, at tagPosition) {
	if field.Tag == nil {
		return
	}
	tag := unquoteLiteral(field.Tag.Value)
	source, param := w.a.parseParameterTags(tag)
	if source == "" {
		return
	}
	for _, name := range goFieldNames(field) {
		reason := w.refusal(name, field, tag, site, at)
		if reason == "" {
			continue
		}
		loc := w.a.fieldLoc(field)
		args := []any{loc, source, param, types.ExprString(field.Type), reason}
		format := ignoredParamWarning
		switch {
		case len(at.path) > 0:
			format, name = reachedParamWarning, strings.Join(at.path, ".")+"."+name
			args = append([]any{w.request}, args...)
		case ast.IsExported(name):
			format = unbindableParamWarning
		}
		w.a.setBindingWarning(loc, fmt.Sprintf(format, append([]any{name}, args...)...))
		return
	}
}

// refusal is why go-bricks refuses the parameter tag tag of the field name,
// in checkTaggedField's order, or "" when it binds the field or the analyzer
// did not resolve enough of its type to tell.
func (w *tagWalk) refusal(name string, field *ast.Field, tag string, site structSite, at tagPosition) string {
	switch {
	case at.nested:
		return reasonNested
	case !ast.IsExported(name):
		return reasonUnexported
	}
	if reason := w.a.unbindableType(field.Type, tag, site); reason != "" {
		return reason
	}
	if at.sealed {
		return reasonUnexportedEmbed
	}
	if w.promoted[name] != (shallowest{depth: at.depth, count: 1}) {
		return reasonHidden
	}
	return ""
}

// unbindableType is why no parameter of type t, written in site under tag,
// binds, or "" when one does or the analyzer cannot tell. Its type is
// resolved as a parameter is, its parentheses shed by typeShape: reflect sees
// (int) as int and *(string) as *string. A field with a param tag is judged
// as a path parameter whatever else it carries, as bindsFromString judges it.
func (a *ProjectAnalyzer) unbindableType(t ast.Expr, tag string, site structSite) string {
	source, _ := a.parseParameterTags(tag)
	if lookupStructTag(tag, tagParam) != "" {
		source = paramTypePath
	}
	c := newResolveCtx(site.file, site.path, true)
	c.env = site.env
	declared := a.typeShape(t)
	r := a.resolveShape(declared, c)
	if a.paramBindsText(declared, &r, source, c) {
		return ""
	}
	reason, _ := paramBindReason(&r, source, c.st.first)
	return reason
}

// reachedStruct is the struct a field's type leads to: through one pointer,
// or through more, or the elements of a slice, array or map (viaElem).
type reachedStruct struct {
	site    structSite
	pointer bool
	viaElem bool
}

// structOf finds the struct a field of type t, written in site, leads to, as
// walkedStruct does. ok is false for a type that leads to none, and for one
// the analyzer cannot read.
func (w *tagWalk) structOf(t ast.Expr, site structSite) (reachedStruct, bool) {
	c := newResolveCtx(site.file, site.path, true)
	c.env = site.env
	s := w.a.typeShape(t)
	var out reachedStruct
	for range maxNamedResolutionDepth {
		if s.Elem != nil { // a pointer, slice, array or map
			out.viaElem = out.viaElem || out.pointer || s.Kind != models.ShapePointer
			out.pointer = out.pointer || s.Kind == models.ShapePointer
			s = *s.Elem
			continue
		}
		if end, ok := w.a.structNamed(s, c); ok {
			out.site = end
			return out, true
		}
		var ok bool
		if s, c, ok = w.a.declaredShape(s, c); !ok {
			return out, false
		}
	}
	return out, false
}

// structNamed is the struct s, written in c's file, names or is: a literal, a
// local or in-module named type reaching one, or an Instantiation of a
// generic one.
func (a *ProjectAnalyzer) structNamed(s models.TypeShape, c resolveCtx) (structSite, bool) {
	switch s.Kind {
	case models.ShapeStruct:
		return structSite{st: s.Struct.Literal, pkg: c.file.Name.Name, file: c.file, path: c.path, env: c.env}, true
	case models.ShapeInstantiation:
		end, ok := a.instantiationStruct(s, c, 0)
		return end.site(), ok
	case models.ShapeNamed:
		if _, bound := c.env[s.Name]; bound {
			return structSite{}, false
		}
		pkg, name := "", s.Name
		if dot := strings.LastIndex(s.Name, "."); dot >= 0 {
			pkg, name = s.Name[:dot], s.Name[dot+1:]
		}
		return a.payloadStructSite(&models.TypeInfo{Package: pkg, Name: name}, c.file, c.path)
	default:
		return structSite{}, false
	}
}

// declaredShape follows s, written in c's file and naming no struct, one step:
// a type parameter to its argument, and a named type or an Instantiation to
// what its one declaration is written as (type Pages []Page). ok is false for
// any other Shape, and for a type declared more than once under build tags.
func (a *ProjectAnalyzer) declaredShape(s models.TypeShape, c resolveCtx) (models.TypeShape, resolveCtx, bool) {
	if s.Kind == models.ShapeInstantiation {
		g, ok := a.genericDeclOf(s.Inst, c)
		if !ok {
			return s, c, false
		}
		dc := c.in(g.site.file, g.site.path)
		dc.env = g.bind(s.Inst.Args, c)
		return a.typeShape(g.spec.Type), dc, true
	}
	if s.Kind != models.ShapeNamed {
		return s, c, false
	}
	if arg, bound := c.env[s.Name]; bound {
		return arg.shape, arg.ctx(c), true
	}
	name := s.Name
	if strings.Contains(name, ".") {
		site, local, ok := a.inModuleTypeSite(name, c.file)
		if !ok {
			return s, c, false
		}
		c, name = c.in(site.file, site.path), local
	}
	decls := a.localTypeDecls(name, c.file, c.path)
	if len(decls) != 1 {
		return s, c, false
	}
	c = c.in(decls[0].file, decls[0].path)
	c.env = nil
	return a.typeShape(decls[0].spec.Type), c, true
}

// key identifies the struct at site under its bindings.
func (w *tagWalk) key(site structSite) string {
	var b strings.Builder
	b.WriteString(w.a.structIdentity(site.st))
	for _, name := range slices.Sorted(maps.Keys(site.env)) {
		arg := site.env[name]
		b.WriteString("\x00" + w.a.argIdentity(arg.shape, arg.site, arg.env, 0))
	}
	return b.String()
}

// goFieldNames is the names reflect reads field under: each it declares, or
// an embedded field's type name.
func goFieldNames(field *ast.Field) []string {
	if field.Names == nil {
		return []string{embeddedFieldName(field.Type)}
	}
	names := make([]string, len(field.Names))
	for i, n := range field.Names {
		names[i] = n.Name
	}
	return names
}
