/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// A script test runs a generated init or sidecar script under a shell. Its
// time is wall-clock waiting, not CPU: the serial download_with_progress polls
// with `sleep 1` (model_storage.go), so every staging run costs at least a
// second, and run one after another they were most of internal/controller's
// ten minutes on CI (#2622). Each owns its temp dir and its httptest origin, so
// they run in parallel.
//
// TestScriptTestsRunInParallel keeps it that way: every top-level test that
// reaches a shell, directly or through a helper, calls t.Parallel(), or says
// why it cannot in a comment containing "serial:" (a wall-clock assertion that
// load would stretch, for example). A test that reaches the shared envtest
// control plane is exempt: the fixture helpers move the package-level testNS,
// so those tests stay serial.
//
// "Reaches" is computed over the package's test files: a declaration reaches a
// shell when its body calls exec.Command or exec.CommandContext with a shell
// ("sh", "bash", or a path ending in /sh or /bash) among its literal
// arguments, or calls either with any program while naming a shell literal
// elsewhere (runGuard's `[]string{"sh"}` picked into a variable), or names
// another declaration that does. Package-level variables count, so a table of
// variants whose run funcs start the shell marks every test that ranges over
// it. Methods are matched by name. The shell's name has to appear as a literal
// in one of those declarations: a command whose argv comes from production
// code (multiple_sources_test.go runs a rendered downloader) is not seen. Any
// parallel test that reaches the shared envtest or testNS is reported too,
// shell or not; only a top-level t.Parallel() is read.
func TestScriptTestsRunInParallel(t *testing.T) {
	violations, scriptTests := scriptTestParallelViolations(t, ".")
	if scriptTests == 0 {
		t.Fatal("found no script tests in internal/controller: the detector is broken, not the rule satisfied")
	}
	for _, v := range violations {
		t.Errorf("%s (#2622)", v)
	}
}

// TestScriptTestRuleBites runs the rule over fixtures: the detector must flag a
// serial script test reached directly, through a helper, through a variant
// table and through a helper that names its shell in a variable, and a
// parallel one that also uses the shared envtest; it must pass a parallel one,
// a "serial:" one, a serial envtest one and a test that never reaches a shell.
func TestScriptTestRuleBites(t *testing.T) {
	violations, scriptTests := scriptTestParallelViolations(t, filepath.Join("testdata", "scripttests"))
	got := map[string]bool{}
	for _, v := range violations {
		got[strings.Fields(v)[1]] = true
	}
	for _, name := range []string{"TestDirectSerial", "TestHelperSerial", "TestVariantSerial", "TestVariableShellSerial", "TestEnvtestParallel"} {
		if !got[name] {
			t.Errorf("the rule did not flag %s; it flagged %v", name, violations)
		}
	}
	for _, name := range []string{"TestDirectParallel", "TestSerialWithReason", "TestEnvtestSerial", "TestNoShell"} {
		if got[name] {
			t.Errorf("the rule flagged %s, which it must pass", name)
		}
	}
	if len(got) != 5 {
		t.Errorf("flagged %d tests, want 5: %v", len(got), violations)
	}
	if scriptTests != 8 {
		t.Errorf("counted %d script tests in the fixtures, want 8 (every one but TestNoShell)", scriptTests)
	}
}

// envtestNames are the declarations that start or share the envtest control
// plane or move the package-level testNS (envtest_shared_test.go). A test that
// reaches one must stay serial.
var envtestNames = map[string]bool{"sharedTestEnv": true, "privateTestEnv": true, "newTestNamespace": true, "testNS": true}

// scriptDecl is one package-level declaration in the parsed test files: a
// func, a method (keyed ".name") or a var.
type scriptDecl struct {
	node     ast.Node
	file     *ast.File
	test     bool
	reaches  map[string]bool
	shell    bool
	via      string
	envtest  bool
	parallel bool
}

// scriptIndex is every declaration of one directory's test files, in source
// order.
type scriptIndex struct {
	fset  *token.FileSet
	decls map[string]*scriptDecl
	order []string
}

// scriptTestParallelViolations parses the *_test.go files in dir and returns
// "file:line (through helper -> ...) TestName" for each serial script test,
// and how many script tests it found.
func scriptTestParallelViolations(t *testing.T, dir string) ([]string, int) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	ix := &scriptIndex{fset: token.NewFileSet(), decls: map[string]*scriptDecl{}}
	for _, p := range paths {
		f, err := parser.ParseFile(ix.fset, p, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		ix.addFile(f)
	}
	ix.propagate()
	return ix.violations()
}

func (ix *scriptIndex) add(name string, d *scriptDecl) {
	if name == "_" || name == "" {
		return
	}
	if prev, ok := ix.decls[name]; ok {
		for k := range d.reaches {
			prev.reaches[k] = true
		}
		prev.shell = prev.shell || d.shell
		return
	}
	ix.decls[name] = d
	ix.order = append(ix.order, name)
}

func (ix *scriptIndex) addFile(f *ast.File) {
	top := map[any]bool{}
	for _, d := range f.Decls {
		switch v := d.(type) {
		case *ast.FuncDecl:
			top[v] = true
		case *ast.GenDecl:
			for _, spec := range v.Specs {
				top[spec] = true
			}
		}
	}
	for _, d := range f.Decls {
		switch v := d.(type) {
		case *ast.FuncDecl:
			refs, shell := scanRefs(v, top)
			name := v.Name.Name
			if v.Recv != nil {
				ix.add("."+name, &scriptDecl{node: v, file: f, reaches: refs, shell: shell})
				continue
			}
			isTest := strings.HasPrefix(name, "Test") && name != "TestMain" &&
				v.Type.Params != nil && len(v.Type.Params.List) == 1
			ix.add(name, &scriptDecl{node: v, file: f, test: isTest, reaches: refs, shell: shell,
				parallel: isTest && callsParallel(v)})
		case *ast.GenDecl:
			if v.Tok != token.VAR {
				continue
			}
			for _, spec := range v.Specs {
				vs := spec.(*ast.ValueSpec)
				refs, shell := scanRefs(vs, top)
				for _, n := range vs.Names {
					ix.add(n.Name, &scriptDecl{node: vs, file: f, reaches: refs, shell: shell})
				}
			}
		}
	}
}

// scanRefs returns the names n refers to and whether it starts a shell itself.
// A plain identifier counts only when it is not declared inside a function (a
// local `start := time.Now()` is not the method start). A selector counts as
// ".name", which only a method declaration answers to.
func scanRefs(n ast.Node, top map[any]bool) (map[string]bool, bool) {
	refs := map[string]bool{}
	shell, execs, names := false, false, false
	var visit func(ast.Node) bool
	visit = func(x ast.Node) bool {
		switch v := x.(type) {
		case *ast.SelectorExpr:
			refs["."+v.Sel.Name] = true
			ast.Inspect(v.X, visit)
			return false
		case *ast.Ident:
			if v.Obj == nil || top[v.Obj.Decl] {
				refs[v.Name] = true
			}
		case *ast.CallExpr:
			if isShellExec(v) {
				shell = true
			}
			if isExec(v) {
				execs = true
			}
		case *ast.BasicLit:
			if isShellLiteral(v) {
				names = true
			}
		}
		return true
	}
	ast.Inspect(n, visit)
	// runGuard picks its shell into a variable (`shell = []string{"sh"}`,
	// then exec.LookPath(shell[0])), so the exec call carries no literal. A
	// declaration that starts any process and names a shell counts.
	return refs, shell || (execs && names)
}

// propagate runs to a fixed point: a declaration reaches a shell (or the
// shared envtest) if anything it names does. Tests are never followed.
func (ix *scriptIndex) propagate() {
	for changed := true; changed; {
		changed = false
		for _, name := range ix.order {
			if ix.step(name) {
				changed = true
			}
		}
	}
}

func (ix *scriptIndex) step(name string) bool {
	d := ix.decls[name]
	changed := false
	for ref := range d.reaches {
		if ref == name {
			continue
		}
		if envtestNames[ref] && !d.envtest {
			d.envtest, changed = true, true
		}
		o, ok := ix.decls[ref]
		if !ok || o.test {
			continue
		}
		if o.shell && !d.shell {
			d.shell, d.via, changed = true, ref, true
		}
		if o.envtest && !d.envtest {
			d.envtest, changed = true, true
		}
	}
	return changed
}

func (ix *scriptIndex) violations() ([]string, int) {
	var out []string
	scriptTests := 0
	for _, name := range ix.order {
		d := ix.decls[name]
		if !d.test {
			continue
		}
		if d.shell {
			scriptTests++
		}
		var why string
		switch {
		case d.parallel && d.envtest:
			why = "is parallel but uses the shared envtest, whose fixture helpers move the package-level testNS: drop t.Parallel()"
		case !d.shell, d.parallel, d.envtest, hasSerialReason(d.file, d.node):
			continue
		default:
			why = "runs a shell script serially: call t.Parallel() first, or add a comment containing \"serial:\" with the reason"
		}
		pos := ix.fset.Position(d.node.Pos())
		var chain []string
		seen := map[string]bool{}
		for at := d; at != nil && at.via != "" && !seen[at.via]; at = ix.decls[at.via] {
			seen[at.via] = true
			chain = append(chain, at.via)
		}
		where := filepath.Base(pos.Filename) + ":" + strconv.Itoa(pos.Line)
		out = append(out, where+" "+name+" "+why+through(chain))
	}
	sort.Strings(out)
	return out, scriptTests
}

// through names the helper chain that took a test to the shell.
func through(chain []string) string {
	if len(chain) == 0 {
		return ""
	}
	return " (reached through " + strings.Join(chain, " -> ") + ")"
}

// isShellExec reports a call to exec.Command or exec.CommandContext with a
// shell among its string-literal arguments.
func isShellExec(call *ast.CallExpr) bool {
	if !isExec(call) {
		return false
	}
	for _, a := range call.Args {
		if lit, ok := a.(*ast.BasicLit); ok && isShellLiteral(lit) {
			return true
		}
	}
	return false
}

// isExec reports a call to exec.Command or exec.CommandContext.
func isExec(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || (sel.Sel.Name != "Command" && sel.Sel.Name != "CommandContext") {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "exec"
}

// isShellLiteral reports a string literal naming a shell: "sh", "bash", or a
// path ending in /sh or /bash.
func isShellLiteral(lit *ast.BasicLit) bool {
	if lit.Kind != token.STRING {
		return false
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		return false
	}
	return s == "sh" || s == "bash" || strings.HasSuffix(s, "/sh") || strings.HasSuffix(s, "/bash")
}

// callsParallel reports a t.Parallel() among the test's own top-level
// statements, which is where it makes the test parallel.
func callsParallel(fn *ast.FuncDecl) bool {
	if fn.Body == nil {
		return false
	}
	for _, st := range fn.Body.List {
		es, ok := st.(*ast.ExprStmt)
		if !ok {
			continue
		}
		call, ok := es.X.(*ast.CallExpr)
		if !ok {
			continue
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Parallel" && len(call.Args) == 0 {
			return true
		}
	}
	return false
}

// hasSerialReason reports a comment containing "serial:" in the test's doc
// comment or body.
func hasSerialReason(f *ast.File, n ast.Node) bool {
	start, end := n.Pos(), n.End()
	if fn, ok := n.(*ast.FuncDecl); ok && fn.Doc != nil {
		start = fn.Doc.Pos()
	}
	for _, cg := range f.Comments {
		if cg.Pos() < start || cg.End() > end {
			continue
		}
		for _, c := range cg.List {
			if strings.Contains(c.Text, "serial:") {
				return true
			}
		}
	}
	return false
}
