package observability

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// Names exempt from the instrument-name suffix rules. The four hand-written
// histograms keep their legacy Prometheus-style _seconds names because
// dashboards and alert rules already reference them; they still declare their
// unit via metric.WithUnit, so only the suffix rule is waived.
var instrumentNameAllowlist = map[string]bool{
	"zino_ci_job_duration_seconds":     true,
	"zino_ci_step_duration_seconds":    true,
	"zino_ci_target_duration_seconds":  true,
	"zino_ci_deploy_lock_wait_seconds": true,
}

var histogramCreators = map[string]bool{
	"Float64Histogram": true,
	"Int64Histogram":   true,
}

var counterCreators = map[string]bool{
	"Int64Counter":                   true,
	"Float64Counter":                 true,
	"Int64UpDownCounter":             true,
	"Float64UpDownCounter":           true,
	"Int64ObservableCounter":         true,
	"Float64ObservableCounter":       true,
	"Int64ObservableUpDownCounter":   true,
	"Float64ObservableUpDownCounter": true,
}

var instrumentCreators = map[string]bool{
	"Int64Counter":                   true,
	"Float64Counter":                 true,
	"Int64UpDownCounter":             true,
	"Float64UpDownCounter":           true,
	"Int64ObservableCounter":         true,
	"Float64ObservableCounter":       true,
	"Int64ObservableUpDownCounter":   true,
	"Float64ObservableUpDownCounter": true,
	"Int64Gauge":                     true,
	"Float64Gauge":                   true,
	"Int64ObservableGauge":           true,
	"Float64ObservableGauge":         true,
	"Int64Histogram":                 true,
	"Float64Histogram":               true,
}

var unitSuffixes = []string{"_seconds", "_bytes", "_milliseconds", "_nanoseconds"}

// moduleRoot walks up from this test file's directory until it finds go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot determine test file path")
	}
	dir := filepath.Dir(thisFile)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod found above test file")
		}
		dir = parent
	}
}

// TestInstrumentDeclarationsLint walks every non-test .go file in the module
// and checks how instruments are declared:
//   - histograms with a string-literal name must pass metric.WithUnit;
//   - instrument names must not embed their own unit suffix, unless allowlisted;
//   - counter names must not end in _total, unless allowlisted.
//
// Calls whose name argument is not a string literal are skipped.
func TestInstrumentDeclarationsLint(t *testing.T) {
	root := moduleRoot(t)

	var violations []string
	var parsed, checked int
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}

		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			violations = append(violations, path+": parse error: "+parseErr.Error())
			return nil
		}
		parsed++

		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			method := sel.Sel.Name
			if !instrumentCreators[method] || len(call.Args) == 0 {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				// Non-literal name: nothing to check statically.
				return true
			}
			instrumentName, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			pos := fset.Position(lit.Pos()).String()
			checked++

			if histogramCreators[method] {
				hasUnit := false
				for _, arg := range call.Args[1:] {
					if opt, ok := arg.(*ast.CallExpr); ok {
						if optSel, ok := opt.Fun.(*ast.SelectorExpr); ok && optSel.Sel.Name == "WithUnit" {
							hasUnit = true
							break
						}
					}
				}
				if !hasUnit {
					violations = append(violations, pos+": histogram "+instrumentName+" is missing metric.WithUnit")
				}
			}

			if !instrumentNameAllowlist[instrumentName] {
				for _, suffix := range unitSuffixes {
					if strings.HasSuffix(instrumentName, suffix) {
						violations = append(violations, pos+": instrument "+instrumentName+" embeds its unit in the name ("+suffix+"); use metric.WithUnit instead")
						break
					}
				}
				if counterCreators[method] && strings.HasSuffix(instrumentName, "_total") {
					violations = append(violations, pos+": counter "+instrumentName+" ends in _total; the Prometheus exposition adds the suffix itself")
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walking module: %v", err)
	}

	// A walker that stops seeing the tree would pass every assertion while
	// checking nothing, which is the false green this lint exists to prevent.
	// This module declares instruments, so seeing none is always a bug here.
	if checked == 0 {
		t.Fatalf("lint parsed %d Go files but found no instrument declarations; the walker or the module root changed", parsed)
	}

	for _, v := range violations {
		t.Error(v)
	}
}
