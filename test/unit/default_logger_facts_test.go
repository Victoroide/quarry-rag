package unit

import (
	"go/ast"
	"go/token"
	"path"
	"strconv"
)

// loggerFacts holds the names through which the Go files of one package reach
// the standard logger. Names are matched without type information, so a name
// that the package reuses for another value is reported conservatively.
type loggerFacts struct {
	// vars are the package-level variables that hold the logger.
	vars map[string]bool
	// fields are the struct field names that hold the logger.
	fields map[string]bool
	// funcs and methods map a function or method name to the result indexes
	// that hold the logger.
	funcs   map[string]map[int]bool
	methods map[string]map[int]bool
	// structs lists the field layout of every struct type declared in the
	// package, by type name. A name declared more than once keeps each layout.
	structs map[string][][]structField
}

// structField is one position of a struct type's field list.
type structField struct {
	// name is the field name; an embedded field is named by its type.
	name string
	// embedsLogger marks an embedded log.Logger or *log.Logger, whose methods
	// the struct promotes.
	embedsLogger bool
}

// packageFile is a parsed Go file with the names it gives the log and slog
// packages.
type packageFile struct {
	// name is the slash path that findings use.
	name       string
	file       *ast.File
	logNames   map[string]bool
	slogNames  map[string]bool
	dotImports []dotImport
}

type dotImport struct {
	path string
	pos  token.Pos
}

func newPackageFile(name string, file *ast.File) (packageFile, error) {
	parsed := packageFile{name: name, file: file, logNames: map[string]bool{}, slogNames: map[string]bool{}}
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return packageFile{}, err
		}
		if importPath != "log" && importPath != "log/slog" {
			continue
		}
		localName := path.Base(importPath)
		if spec.Name != nil {
			switch spec.Name.Name {
			case "_":
				continue
			case ".":
				parsed.dotImports = append(parsed.dotImports, dotImport{path: importPath, pos: spec.Pos()})
				continue
			default:
				localName = spec.Name.Name
			}
		}
		if importPath == "log" {
			parsed.logNames[localName] = true
		} else {
			parsed.slogNames[localName] = true
		}
	}
	return parsed, nil
}

func newLoggerFacts() loggerFacts {
	return loggerFacts{
		vars:    map[string]bool{},
		fields:  map[string]bool{},
		funcs:   map[string]map[int]bool{},
		methods: map[string]map[int]bool{},
		structs: map[string][][]structField{},
	}
}

// empty reports whether the package has no holder, in which case only a file's
// own log.Default() calls can produce a finding.
func (facts *loggerFacts) empty() bool {
	return len(facts.vars) == 0 && len(facts.fields) == 0 && len(facts.funcs) == 0 && len(facts.methods) == 0
}

func (facts *loggerFacts) addVar(name string) bool {
	return addName(facts.vars, name)
}

func (facts *loggerFacts) addField(name string) bool {
	return addName(facts.fields, name)
}

func (facts *loggerFacts) addResult(table map[string]map[int]bool, name string, index int) bool {
	if table[name][index] {
		return false
	}
	if table[name] == nil {
		table[name] = map[int]bool{}
	}
	table[name][index] = true
	return true
}

func addName(set map[string]bool, name string) bool {
	if name == "_" || set[name] {
		return false
	}
	set[name] = true
	return true
}

// packageLoggerFacts collects the variables, struct fields, struct types and
// function or method results through which the files of one package hold the
// standard logger, repeating until the sets stop growing so that holders
// declared in any file, in any order, are found.
func packageLoggerFacts(files []packageFile) loggerFacts {
	facts := newLoggerFacts()
	importsLog := false
	for _, file := range files {
		if len(file.logNames) > 0 {
			importsLog = true
		}
	}
	if !importsLog {
		return facts
	}

	packageVars := map[string]bool{}
	for _, file := range files {
		facts.collectStructs(file)
		for _, decl := range file.file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				if value, ok := spec.(*ast.ValueSpec); ok {
					for _, name := range value.Names {
						packageVars[name.Name] = true
					}
				}
			}
		}
	}

	for grew := true; grew; {
		grew = false
		for _, file := range files {
			if facts.collect(file, packageVars) {
				grew = true
			}
		}
	}
	return facts
}

func (facts *loggerFacts) collectStructs(file packageFile) {
	ast.Inspect(file.file, func(node ast.Node) bool {
		spec, ok := node.(*ast.TypeSpec)
		if !ok {
			return true
		}
		structType, ok := spec.Type.(*ast.StructType)
		if !ok {
			return true
		}
		var layout []structField
		for _, field := range structType.Fields.List {
			if len(field.Names) == 0 {
				name, isLogger := embeddedField(field.Type, file.logNames)
				layout = append(layout, structField{name: name, embedsLogger: isLogger})
				continue
			}
			for _, name := range field.Names {
				layout = append(layout, structField{name: name.Name})
			}
		}
		facts.structs[spec.Name.Name] = append(facts.structs[spec.Name.Name], layout)
		return true
	})
}

// embeddedField names an embedded field by its type and reports whether the
// type is log.Logger or *log.Logger.
func embeddedField(expr ast.Expr, logNames map[string]bool) (name string, isLogger bool) {
	for {
		switch typ := expr.(type) {
		case *ast.StarExpr:
			expr = typ.X
		case *ast.ParenExpr:
			expr = typ.X
		case *ast.IndexExpr:
			expr = typ.X
		case *ast.IndexListExpr:
			expr = typ.X
		case *ast.Ident:
			return typ.Name, false
		case *ast.SelectorExpr:
			pkg, ok := typ.X.(*ast.Ident)
			return typ.Sel.Name, ok && logNames[pkg.Name] && typ.Sel.Name == "Logger"
		default:
			return "", false
		}
	}
}

// collect adds what one file contributes to the facts and reports whether any
// set grew.
func (facts *loggerFacts) collect(file packageFile, packageVars map[string]bool) (grew bool) {
	for _, decl := range file.file.Decls {
		holder := loggerHolder{logNames: file.logNames, facts: facts, aliases: localAliases(decl, file.logNames, facts)}
		note := func(added bool) {
			if added {
				grew = true
			}
		}

		switch decl := decl.(type) {
		case *ast.FuncDecl:
			note(facts.collectResults(decl, holder))
		case *ast.GenDecl:
			if decl.Tok != token.VAR {
				break
			}
			for _, spec := range decl.Specs {
				if value, ok := spec.(*ast.ValueSpec); ok {
					holder.holdingPositions(len(value.Names), value.Values, func(i int) {
						note(facts.addVar(value.Names[i].Name))
					})
				}
			}
		}

		ast.Inspect(decl, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.AssignStmt:
				if node.Tok != token.ASSIGN {
					break
				}
				holder.holdingPositions(len(node.Lhs), node.Rhs, func(i int) {
					switch lhs := unwrapParens(node.Lhs[i]).(type) {
					case *ast.Ident:
						if packageVars[lhs.Name] {
							note(facts.addVar(lhs.Name))
						}
					case *ast.SelectorExpr:
						note(facts.addField(lhs.Sel.Name))
					}
					// h.Logger = log.Default() also makes the struct value h a
					// holder, as a literal that sets the embedded logger does.
					switch owner := facts.embeddedLoggerOwner(node.Lhs[i]).(type) {
					case *ast.Ident:
						if packageVars[owner.Name] {
							note(facts.addVar(owner.Name))
						}
					case *ast.SelectorExpr:
						note(facts.addField(owner.Sel.Name))
					}
				})
			case *ast.CompositeLit:
				layouts := facts.structs[literalTypeName(node.Type)]
				for i, element := range node.Elts {
					if keyed, ok := element.(*ast.KeyValueExpr); ok {
						if key, ok := keyed.Key.(*ast.Ident); ok && holder.holds(keyed.Value) {
							note(facts.addField(key.Name))
						}
						continue
					}
					if !holder.holds(element) {
						continue
					}
					for _, layout := range layouts {
						if i < len(layout) {
							note(facts.addField(layout[i].name))
						}
					}
				}
			}
			return true
		})
	}
	return grew
}

// collectResults records the result indexes of a function or method that hold
// the logger in at least one of its return statements. Returns inside nested
// function literals belong to the literal. A bare return holds the logger at
// the positions of named results that are aliases.
func (facts *loggerFacts) collectResults(decl *ast.FuncDecl, holder loggerHolder) (grew bool) {
	if decl.Body == nil || decl.Type.Results == nil {
		return false
	}
	var resultNames []string
	for _, field := range decl.Type.Results.List {
		if len(field.Names) == 0 {
			resultNames = append(resultNames, "")
			continue
		}
		for _, name := range field.Names {
			resultNames = append(resultNames, name.Name)
		}
	}
	table := facts.funcs
	if decl.Recv != nil {
		table = facts.methods
	}
	add := func(index int) {
		if facts.addResult(table, decl.Name.Name, index) {
			grew = true
		}
	}
	ast.Inspect(decl.Body, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			if len(node.Results) > 0 {
				holder.holdingPositions(len(resultNames), node.Results, add)
				break
			}
			for i, name := range resultNames {
				if name != "" && holder.aliases[name] {
					add(i)
				}
			}
		}
		return true
	})
	return grew
}

// loggerHolder decides whether an expression evaluates to the standard logger,
// or to a struct that embeds it, using the names of one file and the facts of
// its package.
type loggerHolder struct {
	logNames map[string]bool
	facts    *loggerFacts
	// aliases are the identifiers that hold the logger in the declaration
	// under inspection, including the package-level variables.
	aliases map[string]bool
}

func (h loggerHolder) holds(expr ast.Expr) bool {
	switch expr := unwrapParens(expr).(type) {
	case *ast.Ident:
		return h.aliases[expr.Name]
	case *ast.CallExpr:
		return isLogDefaultCall(expr, h.logNames) || h.holdsResult(expr, 0)
	case *ast.SelectorExpr:
		return h.facts.fields[expr.Sel.Name]
	case *ast.UnaryExpr:
		return expr.Op == token.AND && h.holds(expr.X)
	case *ast.CompositeLit:
		return h.holdsLiteral(expr)
	}
	return false
}

// holdsResult reports whether a call returns the logger at index.
func (h loggerHolder) holdsResult(call *ast.CallExpr, index int) bool {
	callee := unwrapParens(call.Fun)
	switch generic := callee.(type) {
	case *ast.IndexExpr:
		callee = unwrapParens(generic.X)
	case *ast.IndexListExpr:
		callee = unwrapParens(generic.X)
	}
	switch callee := callee.(type) {
	case *ast.Ident:
		return h.facts.funcs[callee.Name][index]
	case *ast.SelectorExpr:
		return h.facts.methods[callee.Sel.Name][index]
	}
	return false
}

// holdsLiteral reports whether a composite literal of a struct that embeds
// log.Logger sets the embedded logger to a value that holds the default.
func (h loggerHolder) holdsLiteral(lit *ast.CompositeLit) bool {
	for _, layout := range h.facts.structs[literalTypeName(lit.Type)] {
		for i, element := range lit.Elts {
			if keyed, ok := element.(*ast.KeyValueExpr); ok {
				key, isIdent := keyed.Key.(*ast.Ident)
				if isIdent && h.holds(keyed.Value) && embedsLoggerNamed(layout, key.Name) {
					return true
				}
				continue
			}
			if i < len(layout) && layout[i].embedsLogger && h.holds(element) {
				return true
			}
		}
	}
	return false
}

// embedsLoggerField reports whether a struct type declared in the package
// embeds log.Logger or *log.Logger under name.
func (facts *loggerFacts) embedsLoggerField(name string) bool {
	for _, layouts := range facts.structs {
		for _, layout := range layouts {
			if embedsLoggerNamed(layout, name) {
				return true
			}
		}
	}
	return false
}

// embeddedLoggerOwner returns the struct value whose embedded logger lhs sets,
// or nil when lhs is not X.F with F an embedded logger field of a struct type
// declared in the package. A dereference of X is looked through, so (*p).F names
// p.
func (facts *loggerFacts) embeddedLoggerOwner(lhs ast.Expr) ast.Expr {
	sel, ok := unwrapParens(lhs).(*ast.SelectorExpr)
	if !ok || !facts.embedsLoggerField(sel.Sel.Name) {
		return nil
	}
	owner := unwrapParens(sel.X)
	if star, ok := owner.(*ast.StarExpr); ok {
		owner = unwrapParens(star.X)
	}
	return owner
}

func embedsLoggerNamed(layout []structField, name string) bool {
	for _, field := range layout {
		if field.embedsLogger && field.name == name {
			return true
		}
	}
	return false
}

// literalTypeName names the type of a composite literal, ignoring type
// arguments. It returns "" for literals of types that need other packages.
func literalTypeName(expr ast.Expr) string {
	switch typ := expr.(type) {
	case *ast.Ident:
		return typ.Name
	case *ast.ParenExpr:
		return literalTypeName(typ.X)
	case *ast.IndexExpr:
		return literalTypeName(typ.X)
	case *ast.IndexListExpr:
		return literalTypeName(typ.X)
	}
	return ""
}

// holdingPositions calls hit with every position of a left-hand side of count
// operands whose value holds the logger. The right-hand side is either one
// value per operand or a single call whose results fill the operands.
func (h loggerHolder) holdingPositions(count int, values []ast.Expr, hit func(index int)) {
	switch {
	case len(values) == count:
		for i, value := range values {
			if h.holds(value) {
				hit(i)
			}
		}
	case len(values) == 1 && count > 1:
		if call, ok := unwrapParens(values[0]).(*ast.CallExpr); ok {
			for i := range count {
				if h.holdsResult(call, i) {
					hit(i)
				}
			}
		}
	}
}

// localAliases returns the identifiers that hold the standard logger inside a
// top-level declaration: the package-level holders plus the identifiers that
// the declaration assigns from log.Default(), from another holder or from a
// call whose result holds it. It repeats until the set stops growing, so copies
// written before the original assignment in source order are still followed.
func localAliases(decl ast.Decl, logNames map[string]bool, facts *loggerFacts) map[string]bool {
	aliases := make(map[string]bool, len(facts.vars))
	for name := range facts.vars {
		aliases[name] = true
	}
	holder := loggerHolder{logNames: logNames, facts: facts, aliases: aliases}
	track := func(ident *ast.Ident) bool {
		// A name that is also the log import stays with the package
		// identifier rule, and the blank identifier holds nothing.
		if ident.Name == "_" || logNames[ident.Name] || aliases[ident.Name] {
			return false
		}
		aliases[ident.Name] = true
		return true
	}
	for grew := true; grew; {
		grew = false
		ast.Inspect(decl, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.AssignStmt:
				holder.holdingPositions(len(node.Lhs), node.Rhs, func(i int) {
					target := node.Lhs[i]
					if owner, ok := facts.embeddedLoggerOwner(target).(*ast.Ident); ok {
						// h.Logger = log.Default() makes h hold the logger
						// through its promoted methods.
						target = owner
					}
					if ident, ok := target.(*ast.Ident); ok && track(ident) {
						grew = true
					}
				})
			case *ast.ValueSpec:
				holder.holdingPositions(len(node.Names), node.Values, func(i int) {
					if track(node.Names[i]) {
						grew = true
					}
				})
			}
			return true
		})
	}
	return aliases
}
