package seamguard

import (
	"fmt"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/packages"
)

func TestDefaultRuleTargetsExistInRealRepo(t *testing.T) {
	repoRoot := findKakeraRepoRoot(t)
	rules := defaultRules()
	loaded := loadRulePackages(t, repoRoot, rules)

	if errs := validateRulesExist(repoRoot, rules, loaded); len(errs) > 0 {
		t.Fatalf("seamguard target existence drift detected:\n%s", strings.Join(errs, "\n"))
	}

	// Verify RuleKindReturnSymbol positive target resolution against a real sentinel in core/ports.
	retRule := SeamRule{
		ID:          "T-RET-REAL",
		Active:      true,
		Kind:        RuleKindReturnSymbol,
		CallerScope: []string{"internal/entry/cli"},
		Targets: []SymbolTarget{
			{PkgPath: repoMod + "core/ports", Receiver: ReceiverPackageLevel, Names: []string{"ErrNotFound"}},
		},
		CanonicalAPI:  "ports.ErrNotFound",
		Diagnostic:    "test real sentinel resolution",
		ActivationRef: "test",
	}
	if errs := validateRulesExist(repoRoot, []SeamRule{retRule}, loaded); len(errs) > 0 {
		t.Fatalf("expected real ReturnSymbol target to resolve, got:\n%s", strings.Join(errs, "\n"))
	}

	verifyDriftDetectionNegativeCases(t, repoRoot, rules, loaded)
}

func verifyDriftDetectionNegativeCases(t *testing.T, repoRoot string, baseRules []SeamRule, loaded map[string]*packages.Package) {
	t.Helper()
	cases := []struct {
		name string
		rule SeamRule
		want string
	}{
		{
			name: "misspelled AllowedOuterLockFields",
			rule: SeamRule{
				ID:          "NEG-LOCK",
				Active:      true,
				Kind:        RuleKindCall,
				CallerScope: []string{"internal/host/engine/bt"},
				AllowedOuterLockFields: []SymbolTarget{
					{PkgPath: repoMod + "internal/host/engine/bt", Receiver: "Session", Names: []string{"updateMux"}},
				},
			},
			want: "updateMux",
		},
		{
			name: "misspelled AllowFuncs",
			rule: SeamRule{
				ID:          "NEG-ALLOWFUNC",
				Active:      true,
				Kind:        RuleKindCall,
				CallerScope: []string{"internal/host/engine/bt"},
				AllowFuncs:  []string{"resolvedTorrentInfoHashX"},
			},
			want: "resolvedTorrentInfoHashX",
		},
		{
			name: "misspelled Target method",
			rule: SeamRule{
				ID:          "NEG-METHOD",
				Active:      true,
				Kind:        RuleKindCall,
				CallerScope: []string{"core/internal/rangesteal"},
				Targets: []SymbolTarget{
					{PkgPath: repoMod + "core/ports", Receiver: "RandomAccessFile", Names: []string{"WriteAtTypo"}},
				},
			},
			want: "WriteAtTypo",
		},
		{
			name: "misspelled SymbolAny receiver",
			rule: SeamRule{
				ID:          "NEG-RECV",
				Active:      true,
				Kind:        RuleKindCall,
				CallerScope: []string{"internal/host/engine/bt"},
				Targets: []SymbolTarget{
					{PkgPath: "github.com/anacrolix/torrent", Receiver: "NonExistentPeerConn", Names: []string{SymbolAny}},
				},
			},
			want: "NonExistentPeerConn",
		},
		{
			name: "missing CallerScope directory",
			rule: SeamRule{
				ID:          "NEG-SCOPE",
				Active:      true,
				Kind:        RuleKindRawANSISGR,
				CallerScope: []string{"internal/host/does_not_exist"},
			},
			want: "internal/host/does_not_exist",
		},
		{
			name: "misspelled RuleKindReturnSymbol sentinel",
			rule: SeamRule{
				ID:          "NEG-RET",
				Active:      true,
				Kind:        RuleKindReturnSymbol,
				CallerScope: []string{"internal/entry/cli"},
				Targets: []SymbolTarget{
					{PkgPath: repoMod + "core/ports", Receiver: ReceiverPackageLevel, Names: []string{"ErrDoesNotExist"}},
				},
			},
			want: "ErrDoesNotExist",
		},
	}

	if len(baseRules) == 0 {
		t.Fatal("defaultRules returned empty")
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := validateRulesExist(repoRoot, []SeamRule{tc.rule}, loaded)
			joined := strings.Join(errs, "\n")
			if len(errs) == 0 || !strings.Contains(joined, tc.want) {
				t.Fatalf("expected validation error mentioning %q, got: %v", tc.want, errs)
			}
		})
	}
}

func findKakeraRepoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	cur := wd
	for {
		wSt, wErr := os.Stat(filepath.Join(cur, "go.work"))
		mSt, mErr := os.Stat(filepath.Join(cur, "go.mod"))
		if wErr == nil && !wSt.IsDir() && mErr == nil && !mSt.IsDir() {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			t.Fatalf("failed to locate Kakera repo root containing go.work + go.mod above %s", wd)
		}
		cur = parent
	}
}

func loadRulePackages(t *testing.T, repoRoot string, rules []SeamRule) map[string]*packages.Package {
	t.Helper()
	pkgSet := make(map[string]bool)
	for _, r := range rules {
		for _, tgt := range r.Targets {
			pkgSet[tgt.PkgPath] = true
		}
		for _, tgt := range r.KVTargets {
			pkgSet[tgt.PkgPath] = true
		}
		for _, tgt := range r.AllowedOuterLockFields {
			pkgSet[tgt.PkgPath] = true
		}
		if len(r.AllowFuncs) > 0 {
			for _, p := range collectScopePackages(repoRoot, r.CallerScope) {
				pkgSet[p] = true
			}
		}
	}
	pkgPaths := make([]string, 0, len(pkgSet))
	for p := range pkgSet {
		pkgPaths = append(pkgPaths, p)
	}
	slices.Sort(pkgPaths)

	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
			packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Dir: repoRoot,
		Env: buildGoWorkEnv(filepath.Join(repoRoot, "go.work")),
	}
	pkgs, err := packages.Load(cfg, pkgPaths...)
	if err != nil {
		t.Fatalf("packages.Load(%v): %v", pkgPaths, err)
	}
	loaded := make(map[string]*packages.Package, len(pkgs))
	for _, pkg := range pkgs {
		if len(pkg.Errors) > 0 {
			t.Fatalf("package %s failed to load: %v", pkg.PkgPath, pkg.Errors)
		}
		loaded[pkg.PkgPath] = pkg
	}
	return loaded
}

func buildGoWorkEnv(goWorkPath string) []string {
	raw := os.Environ()
	env := make([]string, 0, len(raw)+1)
	for _, kv := range raw {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "GOWORK") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GOWORK="+goWorkPath)
}

func collectScopePackages(repoRoot string, scopes []string) []string {
	var out []string
	for _, sc := range scopes {
		root := filepath.Join(repoRoot, filepath.FromSlash(sc))
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			hasGo, hErr := hasDirectGoFile(p)
			if hErr == nil && hasGo {
				rel, rErr := filepath.Rel(repoRoot, p)
				if rErr == nil {
					out = append(out, repoMod+filepath.ToSlash(rel))
				}
			}
			return nil
		})
	}
	return out
}

func hasDirectGoFile(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
			return true, nil
		}
	}
	return false, nil
}

func validateRulesExist(repoRoot string, rules []SeamRule, loaded map[string]*packages.Package) []string {
	var errs []string
	for _, r := range rules {
		for _, p := range r.CallerScope {
			if errMsg := checkRepoScopeDir(repoRoot, r.ID, "CallerScope", p); errMsg != "" {
				errs = append(errs, errMsg)
			}
		}
		for _, p := range r.AllowPkgs {
			if errMsg := checkRepoScopeDir(repoRoot, r.ID, "AllowPkgs", p); errMsg != "" {
				errs = append(errs, errMsg)
			}
		}
		for _, tgt := range r.Targets {
			errs = append(errs, checkSymbolTarget(repoRoot, r.ID, "Targets", tgt, false, loaded)...)
		}
		for _, tgt := range r.KVTargets {
			errs = append(errs, checkSymbolTarget(repoRoot, r.ID, "KVTargets", tgt, false, loaded)...)
		}
		for _, tgt := range r.AllowedOuterLockFields {
			errs = append(errs, checkSymbolTarget(repoRoot, r.ID, "AllowedOuterLockFields", tgt, true, loaded)...)
		}
		for _, fnName := range r.AllowFuncs {
			if !allowFuncExistsInScope(r.CallerScope, fnName, loaded) {
				errs = append(errs, fmt.Sprintf("%s: AllowFuncs %q not found as package-level func under CallerScope %v", r.ID, fnName, r.CallerScope))
			}
		}
	}
	return errs
}

func checkRepoScopeDir(repoRoot, ruleID, field, relDir string) string {
	abs := filepath.Join(repoRoot, filepath.FromSlash(relDir))
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return fmt.Sprintf("%s: %s dir %q does not exist under repo root", ruleID, field, relDir)
	}
	foundGo := false
	_ = filepath.WalkDir(abs, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".go") {
			foundGo = true
			return fs.SkipAll
		}
		return nil
	})
	if !foundGo {
		return fmt.Sprintf("%s: %s dir %q contains no .go files", ruleID, field, relDir)
	}
	return ""
}

func checkSymbolTarget(repoRoot, ruleID, field string, tgt SymbolTarget, requireStructField bool, loaded map[string]*packages.Package) []string {
	pkg, ok := loaded[tgt.PkgPath]
	if !ok || pkg == nil || pkg.Types == nil {
		return []string{fmt.Sprintf("%s: %s package %q was not loaded", ruleID, field, tgt.PkgPath)}
	}
	var errs []string
	if strings.HasPrefix(tgt.PkgPath, vetutil.RootModule+"/") {
		errs = append(errs, checkLocalRepoFiles(repoRoot, ruleID, tgt.PkgPath, pkg.GoFiles)...)
	}
	scope := pkg.Types.Scope()
	if tgt.Receiver == ReceiverPackageLevel {
		return append(errs, checkPackageLevelSymbols(ruleID, field, tgt, scope)...)
	}
	if tgt.Receiver == ReceiverAny {
		return append(errs, checkWildcardReceiverSymbols(ruleID, field, tgt, pkg.Types)...)
	}
	tn, ok := scope.Lookup(tgt.Receiver).(*types.TypeName)
	if !ok || tn == nil {
		return append(errs, fmt.Sprintf("%s: %s receiver type %s.%s not found", ruleID, field, tgt.PkgPath, tgt.Receiver))
	}
	return append(errs, checkReceiverMembers(ruleID, field, tgt, pkg.Types, tn, requireStructField)...)
}

func checkLocalRepoFiles(repoRoot, ruleID, pkgPath string, goFiles []string) []string {
	if len(goFiles) == 0 {
		return []string{fmt.Sprintf("%s: local repo package %q has 0 GoFiles", ruleID, pkgPath)}
	}
	for _, f := range goFiles {
		rel, err := filepath.Rel(repoRoot, f)
		if err != nil || strings.HasPrefix(rel, "..") {
			return []string{fmt.Sprintf("%s: local repo package %q resolved outside repo root: %s", ruleID, pkgPath, f)}
		}
	}
	return nil
}

func checkPackageLevelSymbols(ruleID, field string, tgt SymbolTarget, scope *types.Scope) []string {
	var errs []string
	for _, name := range tgt.Names {
		if name == SymbolAny {
			if len(scope.Names()) == 0 {
				errs = append(errs, fmt.Sprintf("%s: %s package %q has empty scope", ruleID, field, tgt.PkgPath))
			}
			continue
		}
		if scope.Lookup(name) == nil {
			errs = append(errs, fmt.Sprintf("%s: %s symbol %s.%s not found", ruleID, field, tgt.PkgPath, name))
		}
	}
	return errs
}

func checkWildcardReceiverSymbols(ruleID, field string, tgt SymbolTarget, pkg *types.Package) []string {
	var errs []string
	scope := pkg.Scope()
	for _, name := range tgt.Names {
		if name == SymbolAny {
			continue
		}
		found := false
		for _, sym := range scope.Names() {
			if tn, ok := scope.Lookup(sym).(*types.TypeName); ok {
				if obj, _, _ := types.LookupFieldOrMethod(tn.Type(), true, pkg, name); obj != nil {
					found = true
					break
				}
			}
		}
		if !found {
			errs = append(errs, fmt.Sprintf("%s: %s wildcard receiver symbol %s.*.%s not found", ruleID, field, tgt.PkgPath, name))
		}
	}
	return errs
}

func checkReceiverMembers(ruleID, field string, tgt SymbolTarget, pkg *types.Package, tn *types.TypeName, requireStructField bool) []string {
	var errs []string
	if requireStructField {
		if _, ok := tn.Type().Underlying().(*types.Struct); !ok {
			return []string{fmt.Sprintf("%s: %s receiver %s.%s is not a struct", ruleID, field, tgt.PkgPath, tgt.Receiver)}
		}
	}
	for _, name := range tgt.Names {
		if name == SymbolAny {
			if types.NewMethodSet(tn.Type()).Len() == 0 && types.NewMethodSet(types.NewPointer(tn.Type())).Len() == 0 {
				errs = append(errs, fmt.Sprintf("%s: %s receiver %s.%s has 0 methods", ruleID, field, tgt.PkgPath, tgt.Receiver))
			}
			continue
		}
		obj, _, _ := types.LookupFieldOrMethod(tn.Type(), true, pkg, name)
		if obj == nil {
			errs = append(errs, fmt.Sprintf("%s: %s member %s.%s.%s not found", ruleID, field, tgt.PkgPath, tgt.Receiver, name))
			continue
		}
		if requireStructField {
			if v, ok := obj.(*types.Var); !ok || !v.IsField() {
				errs = append(errs, fmt.Sprintf("%s: %s %s.%s.%s is not a struct field", ruleID, field, tgt.PkgPath, tgt.Receiver, name))
			}
		}
	}
	return errs
}

func allowFuncExistsInScope(scopes []string, fnName string, loaded map[string]*packages.Package) bool {
	for pkgPath, pkg := range loaded {
		if pkg == nil || pkg.Types == nil || !strings.HasPrefix(pkgPath, repoMod) {
			continue
		}
		relPkg := strings.TrimPrefix(pkgPath, repoMod)
		if len(scopes) > 0 && !matchesAnyPkgPrefix(relPkg, scopes) {
			continue
		}
		if fn, ok := pkg.Types.Scope().Lookup(fnName).(*types.Func); ok && fn != nil && declaredRecvName(fn) == "" {
			return true
		}
	}
	return false
}
