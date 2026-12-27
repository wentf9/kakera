package vetutil_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
)

type pkgClassCase struct {
	name            string
	pkgPath         string
	wantClass       vetutil.PackageClass
	wantSubpath     string
	wantRepo        bool
	wantCore        bool
	wantExtTest     bool
	wantAllowBareGo bool
	wantAllowOSFS   bool
	wantAllowSys    bool
	wantAllowHook   bool
	wantAllowCtx    bool
	wantAllowSecret bool
	wantAllowNolint bool
}

func TestClassifyPackageAndWhitelists(t *testing.T) {
	const root = vetutil.RootModule
	tests := []pkgClassCase{
		{name: "domain_algebraic", pkgPath: root + "/core/domain/algebraic", wantClass: vetutil.ClassCoreDomain, wantSubpath: "core/domain/algebraic", wantRepo: true, wantCore: true},
		{name: "domain_pathalg", pkgPath: root + "/core/domain/pathalg", wantClass: vetutil.ClassCoreDomain, wantSubpath: "core/domain/pathalg", wantRepo: true, wantCore: true},
		{
			name: "domain_secret", pkgPath: root + "/core/domain/secret",
			wantClass: vetutil.ClassCoreDomain, wantSubpath: "core/domain/secret",
			wantRepo: true, wantCore: true, wantAllowSecret: true,
		},
		{
			name: "domain_secret_ext_test", pkgPath: root + "/core/domain/secret_test",
			wantClass: vetutil.ClassCoreDomain, wantSubpath: "core/domain/secret",
			wantRepo: true, wantCore: true, wantExtTest: true,
		},
		{name: "domain_redact", pkgPath: root + "/core/domain/redact", wantClass: vetutil.ClassCoreDomain, wantSubpath: "core/domain/redact", wantRepo: true, wantCore: true},
		{name: "domain_interval", pkgPath: root + "/core/domain/interval", wantClass: vetutil.ClassCoreDomain, wantSubpath: "core/domain/interval", wantRepo: true, wantCore: true},
		{name: "domain_option", pkgPath: root + "/core/domain/option", wantClass: vetutil.ClassCoreDomain, wantSubpath: "core/domain/option", wantRepo: true, wantCore: true},
		{name: "domain_task", pkgPath: root + "/core/domain/task", wantClass: vetutil.ClassCoreDomain, wantSubpath: "core/domain/task", wantRepo: true, wantCore: true},
		{name: "domain_fsm", pkgPath: root + "/core/domain/fsm", wantClass: vetutil.ClassCoreDomain, wantSubpath: "core/domain/fsm", wantRepo: true, wantCore: true},

		{
			name: "core_conc", pkgPath: root + "/core/conc",
			wantClass: vetutil.ClassCoreConc, wantSubpath: "core/conc",
			wantRepo: true, wantCore: true, wantAllowBareGo: true, wantAllowNolint: true,
		},
		{
			name: "core_conc_whitebox_variant", pkgPath: root + "/core/conc [" + root + "/core/conc.test]",
			wantClass: vetutil.ClassCoreConc, wantSubpath: "core/conc",
			wantRepo: true, wantCore: true, wantAllowBareGo: true, wantAllowNolint: true,
		},
		{
			name: "core_conc_ext_test", pkgPath: root + "/core/conc_test",
			wantClass: vetutil.ClassCoreConc, wantSubpath: "core/conc",
			wantRepo: true, wantCore: true, wantExtTest: true,
		},
		{name: "core_events", pkgPath: root + "/core/events", wantClass: vetutil.ClassCoreEvents, wantSubpath: "core/events", wantRepo: true, wantCore: true},
		{name: "core_ports", pkgPath: root + "/core/ports", wantClass: vetutil.ClassCorePorts, wantSubpath: "core/ports", wantRepo: true, wantCore: true},
		{name: "core_ports_tck", pkgPath: root + "/core/ports/tck", wantClass: vetutil.ClassCoreTCK, wantSubpath: "core/ports/tck", wantRepo: true, wantCore: true},
		{
			name: "core_osfs", pkgPath: root + "/core/osfs",
			wantClass: vetutil.ClassCoreOSFS, wantSubpath: "core/osfs",
			wantRepo: true, wantCore: true, wantAllowOSFS: true, wantAllowNolint: true,
		},
		{
			name: "core_osfs_ext_test", pkgPath: root + "/core/osfs_test",
			wantClass: vetutil.ClassCoreOSFS, wantSubpath: "core/osfs",
			wantRepo: true, wantCore: true, wantExtTest: true,
		},
		{name: "core_engine", pkgPath: root + "/core/engine", wantClass: vetutil.ClassCoreEngine, wantSubpath: "core/engine", wantRepo: true, wantCore: true},
		{
			name: "core_engine_assembly", pkgPath: root + "/core/engine/internal/assembly",
			wantClass: vetutil.ClassCoreEngine, wantSubpath: "core/engine/internal/assembly",
			wantRepo: true, wantCore: true,
		},
		{
			name: "core_foundation_actor", pkgPath: root + "/core/internal/foundation/actor",
			wantClass: vetutil.ClassCoreFoundation, wantSubpath: "core/internal/foundation/actor",
			wantRepo: true, wantCore: true,
		},
		{
			name: "core_foundation_limiter", pkgPath: root + "/core/internal/foundation/limiter",
			wantClass: vetutil.ClassCoreFoundation, wantSubpath: "core/internal/foundation/limiter",
			wantRepo: true, wantCore: true,
		},
		{
			name: "core_kernel_rangesteal", pkgPath: root + "/core/internal/rangesteal",
			wantClass: vetutil.ClassCoreKernel, wantSubpath: "core/internal/rangesteal",
			wantRepo: true, wantCore: true,
		},
		{
			name: "core_kernel_scheduler", pkgPath: root + "/core/internal/scheduler",
			wantClass: vetutil.ClassCoreKernel, wantSubpath: "core/internal/scheduler",
			wantRepo: true, wantCore: true,
		},
		{
			name: "core_sim", pkgPath: root + "/core/internal/sim",
			wantClass: vetutil.ClassCoreSim, wantSubpath: "core/internal/sim",
			wantRepo: true, wantCore: true,
		},
		{
			name: "core_sim_ext_test", pkgPath: root + "/core/internal/sim_test",
			wantClass: vetutil.ClassCoreSim, wantSubpath: "core/internal/sim",
			wantRepo: true, wantCore: true, wantExtTest: true,
		},

		{name: "root_leaf_routeprefix", pkgPath: root + "/internal/routeprefix", wantClass: vetutil.ClassRootLeaf, wantSubpath: "internal/routeprefix", wantRepo: true},
		{
			name: "root_leaf_routeprefix_ext_test", pkgPath: root + "/internal/routeprefix_test",
			wantClass: vetutil.ClassRootLeaf, wantSubpath: "internal/routeprefix",
			wantRepo: true, wantExtTest: true,
		},

		{name: "host_config", pkgPath: root + "/internal/host/config", wantClass: vetutil.ClassHost, wantSubpath: "internal/host/config", wantRepo: true, wantAllowSecret: true},
		{name: "host_sqlite", pkgPath: root + "/internal/host/storage/sqlite", wantClass: vetutil.ClassHost, wantSubpath: "internal/host/storage/sqlite", wantRepo: true},
		{name: "host_disk", pkgPath: root + "/internal/host/disk", wantClass: vetutil.ClassHost, wantSubpath: "internal/host/disk", wantRepo: true},
		{
			name: "host_httpauth", pkgPath: root + "/internal/host/httpauth",
			wantClass: vetutil.ClassHost, wantSubpath: "internal/host/httpauth",
			wantRepo: true, wantAllowSecret: true,
		},
		{
			name: "host_httpauth_ext_test", pkgPath: root + "/internal/host/httpauth_test",
			wantClass: vetutil.ClassHost, wantSubpath: "internal/host/httpauth",
			wantRepo: true, wantExtTest: true,
		},
		{name: "host_engine", pkgPath: root + "/internal/host/engine", wantClass: vetutil.ClassHost, wantSubpath: "internal/host/engine", wantRepo: true},
		{name: "host_engine_http", pkgPath: root + "/internal/host/engine/http", wantClass: vetutil.ClassHost, wantSubpath: "internal/host/engine/http", wantRepo: true, wantAllowSecret: true},
		{name: "host_engine_bt", pkgPath: root + "/internal/host/engine/bt", wantClass: vetutil.ClassHost, wantSubpath: "internal/host/engine/bt", wantRepo: true},
		{name: "host_engine_hls", pkgPath: root + "/internal/host/engine/hls", wantClass: vetutil.ClassHost, wantSubpath: "internal/host/engine/hls", wantRepo: true},
		{name: "host_engine_dash", pkgPath: root + "/internal/host/engine/dash", wantClass: vetutil.ClassHost, wantSubpath: "internal/host/engine/dash", wantRepo: true},
		{
			name: "host_engine_extproto", pkgPath: root + "/internal/host/engine/extproto",
			wantClass: vetutil.ClassHost, wantSubpath: "internal/host/engine/extproto",
			wantRepo: true, wantAllowSecret: true,
		},
		{
			name: "host_engine_extproto_ext_test", pkgPath: root + "/internal/host/engine/extproto_test",
			wantClass: vetutil.ClassHost, wantSubpath: "internal/host/engine/extproto",
			wantRepo: true, wantExtTest: true,
		},
		{name: "host_hook", pkgPath: root + "/internal/host/hook", wantClass: vetutil.ClassHost, wantSubpath: "internal/host/hook", wantRepo: true, wantAllowHook: true, wantAllowSecret: true},
		{name: "host_hook_ext_test", pkgPath: root + "/internal/host/hook_test", wantClass: vetutil.ClassHost, wantSubpath: "internal/host/hook", wantRepo: true, wantExtTest: true},
		{
			name: "host_automation", pkgPath: root + "/internal/host/automation",
			wantClass: vetutil.ClassHost, wantSubpath: "internal/host/automation",
			wantRepo: true, wantAllowSecret: true,
		},
		{
			name: "host_automation_ext_test", pkgPath: root + "/internal/host/automation_test",
			wantClass: vetutil.ClassHost, wantSubpath: "internal/host/automation",
			wantRepo: true, wantExtTest: true,
		},
		{
			name: "host_sys", pkgPath: root + "/internal/host/sys",
			wantClass: vetutil.ClassHost, wantSubpath: "internal/host/sys",
			wantRepo: true, wantAllowSys: true, wantAllowSecret: true, wantAllowNolint: true,
		},
		{name: "host_sys_ext_test", pkgPath: root + "/internal/host/sys_test", wantClass: vetutil.ClassHost, wantSubpath: "internal/host/sys", wantRepo: true, wantExtTest: true},

		{name: "entry_httpserver", pkgPath: root + "/internal/entry/httpserver", wantClass: vetutil.ClassEntry, wantSubpath: "internal/entry/httpserver", wantRepo: true, wantAllowSecret: true},
		{
			name: "entry_httpserver_ext_test", pkgPath: root + "/internal/entry/httpserver_test",
			wantClass: vetutil.ClassEntry, wantSubpath: "internal/entry/httpserver",
			wantRepo: true, wantExtTest: true,
		},
		{name: "entry_aria2rpc", pkgPath: root + "/internal/entry/aria2rpc", wantClass: vetutil.ClassEntry, wantSubpath: "internal/entry/aria2rpc", wantRepo: true, wantAllowSecret: true},
		{name: "entry_api", pkgPath: root + "/internal/entry/api", wantClass: vetutil.ClassEntry, wantSubpath: "internal/entry/api", wantRepo: true},
		{name: "entry_compat", pkgPath: root + "/internal/entry/compat", wantClass: vetutil.ClassEntry, wantSubpath: "internal/entry/compat", wantRepo: true},
		{name: "entry_qbittorrent", pkgPath: root + "/internal/entry/qbittorrent", wantClass: vetutil.ClassEntry, wantSubpath: "internal/entry/qbittorrent", wantRepo: true},
		{name: "entry_transmission", pkgPath: root + "/internal/entry/transmission", wantClass: vetutil.ClassEntry, wantSubpath: "internal/entry/transmission", wantRepo: true},
		{name: "entry_webui", pkgPath: root + "/internal/entry/webui", wantClass: vetutil.ClassEntry, wantSubpath: "internal/entry/webui", wantRepo: true},
		{name: "entry_cli", pkgPath: root + "/internal/entry/cli", wantClass: vetutil.ClassEntry, wantSubpath: "internal/entry/cli", wantRepo: true},
		{name: "entry_tui", pkgPath: root + "/internal/entry/tui", wantClass: vetutil.ClassEntry, wantSubpath: "internal/entry/tui", wantRepo: true},
		{name: "entry_termstyle", pkgPath: root + "/internal/termstyle", wantClass: vetutil.ClassEntry, wantSubpath: "internal/termstyle", wantRepo: true},
		{name: "cmd_kakera", pkgPath: root + "/cmd/kakera", wantClass: vetutil.ClassCmd, wantSubpath: "cmd/kakera", wantRepo: true},
		{name: "test_conformance", pkgPath: root + "/test/conformance", wantClass: vetutil.ClassTest, wantSubpath: "test/conformance", wantRepo: true},
		{name: "tool_root", pkgPath: vetutil.ToolModule, wantClass: vetutil.ClassTool, wantSubpath: "tools/kakeravet", wantRepo: true},
		{name: "tool_vetutil", pkgPath: vetutil.ToolModule + "/internal/vetutil", wantClass: vetutil.ClassTool, wantSubpath: "tools/kakeravet/internal/vetutil", wantRepo: true},
		{
			name: "tool_vetutil_ext_test", pkgPath: vetutil.ToolModule + "/internal/vetutil_test",
			wantClass: vetutil.ClassTool, wantSubpath: "tools/kakeravet/internal/vetutil",
			wantRepo: true, wantExtTest: true,
		},
		{name: "script_ci", pkgPath: root + "/scripts/ci", wantClass: vetutil.ClassScript, wantSubpath: "scripts/ci", wantRepo: true},
		{name: "script_release", pkgPath: root + "/scripts/release", wantClass: vetutil.ClassScript, wantSubpath: "scripts/release", wantRepo: true},

		{name: "unregistered_root_module", pkgPath: root, wantClass: vetutil.ClassUnknown, wantSubpath: "", wantRepo: true},
		{name: "unregistered_core_root", pkgPath: vetutil.CoreModule, wantClass: vetutil.ClassUnknown, wantSubpath: "core", wantRepo: true, wantCore: true},
		{name: "unregistered_core_mystery", pkgPath: root + "/core/mystery", wantClass: vetutil.ClassUnknown, wantSubpath: "core/mystery", wantRepo: true, wantCore: true},
		{name: "unregistered_core_domain_rogue", pkgPath: root + "/core/domain/rogue", wantClass: vetutil.ClassUnknown, wantSubpath: "core/domain/rogue", wantRepo: true, wantCore: true},
		{
			name: "unregistered_core_domain_subpkg", pkgPath: root + "/core/domain/secret/leak",
			wantClass: vetutil.ClassUnknown, wantSubpath: "core/domain/secret/leak",
			wantRepo: true, wantCore: true,
		},
		{name: "unregistered_core_osfs_subpkg", pkgPath: root + "/core/osfs/rogue", wantClass: vetutil.ClassUnknown, wantSubpath: "core/osfs/rogue", wantRepo: true, wantCore: true},
		{
			name: "unregistered_core_foundation_rogue", pkgPath: root + "/core/internal/foundation/rogue",
			wantClass: vetutil.ClassUnknown, wantSubpath: "core/internal/foundation/rogue",
			wantRepo: true, wantCore: true,
		},
		{name: "unregistered_internal_rogue", pkgPath: root + "/internal/rogue", wantClass: vetutil.ClassUnknown, wantSubpath: "internal/rogue", wantRepo: true},
		{name: "unregistered_host_rogue", pkgPath: root + "/internal/host/rogue", wantClass: vetutil.ClassUnknown, wantSubpath: "internal/host/rogue", wantRepo: true},
		{
			name: "unregistered_host_automation_subpkg", pkgPath: root + "/internal/host/automation/subpkg",
			wantClass: vetutil.ClassUnknown, wantSubpath: "internal/host/automation/subpkg",
			wantRepo: true,
		},
		{name: "unregistered_entry_rogue", pkgPath: root + "/internal/entry/rogue", wantClass: vetutil.ClassUnknown, wantSubpath: "internal/entry/rogue", wantRepo: true},
		{
			name: "unregistered_entry_httpserver_subpkg", pkgPath: root + "/internal/entry/httpserver/subpkg",
			wantClass: vetutil.ClassUnknown, wantSubpath: "internal/entry/httpserver/subpkg", wantRepo: true,
		},
		{name: "unregistered_entry_compat_subpkg", pkgPath: root + "/internal/entry/compat/subpkg", wantClass: vetutil.ClassUnknown, wantSubpath: "internal/entry/compat/subpkg", wantRepo: true},
		{name: "unregistered_routeprefix_subpkg", pkgPath: root + "/internal/routeprefix/subpkg", wantClass: vetutil.ClassUnknown, wantSubpath: "internal/routeprefix/subpkg", wantRepo: true},
		{name: "unregistered_routeprefix_prefix_spoof", pkgPath: root + "/internal/routeprefixx", wantClass: vetutil.ClassUnknown, wantSubpath: "internal/routeprefixx", wantRepo: true},
		{name: "unregistered_termstyle_prefix_spoof", pkgPath: root + "/internal/termstylex", wantClass: vetutil.ClassUnknown, wantSubpath: "internal/termstylex", wantRepo: true},
		{name: "unregistered_tool_prefix_spoof", pkgPath: root + "/tools/kakeravetx", wantClass: vetutil.ClassUnknown, wantSubpath: "tools/kakeravetx", wantRepo: true},
		{name: "unregistered_scripts_prefix_spoof", pkgPath: root + "/scriptsx/ci", wantClass: vetutil.ClassUnknown, wantSubpath: "scriptsx/ci", wantRepo: true},

		{name: "stdlib_fmt", pkgPath: "fmt", wantClass: vetutil.ClassStdlib},
		{name: "stdlib_json_v2", pkgPath: "encoding/json/v2", wantClass: vetutil.ClassStdlib},
		{name: "stdlib_runtime_secret", pkgPath: "runtime/secret", wantClass: vetutil.ClassStdlib},
		{name: "cgo_pseudo_pkg", pkgPath: "C", wantClass: vetutil.ClassCGO},
		{name: "external_tools", pkgPath: "golang.org/x/tools/go/analysis", wantClass: vetutil.ClassExternal},
		{name: "external_sqlite", pkgPath: "modernc.org/sqlite", wantClass: vetutil.ClassExternal},
		{name: "external_module_prefix_spoof", pkgPath: root + "2/core/conc", wantClass: vetutil.ClassExternal},
		{name: "empty_path_unknown", pkgPath: "", wantClass: vetutil.ClassUnknown},
		{name: "relative_dot_unknown", pkgPath: "./local", wantClass: vetutil.ClassUnknown},
		{name: "relative_dotdot_unknown", pkgPath: "../parent", wantClass: vetutil.ClassUnknown},
		{name: "leading_slash_unknown", pkgPath: "/abs/path", wantClass: vetutil.ClassUnknown},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertPkgClassCase(t, tc)
		})
	}
}

func assertPkgClassCase(t *testing.T, tc pkgClassCase) {
	t.Helper()
	info := vetutil.ClassifyPackage(tc.pkgPath)
	if info.Class != tc.wantClass || info.Subpath != tc.wantSubpath ||
		info.IsRepo != tc.wantRepo || info.IsCore != tc.wantCore || info.IsExternalTest != tc.wantExtTest {
		t.Fatalf("ClassifyPackage(%q) = %+v, want class=%v subpath=%q repo=%v core=%v ext=%v",
			tc.pkgPath, info, tc.wantClass, tc.wantSubpath, tc.wantRepo, tc.wantCore, tc.wantExtTest)
	}
	if info.Class.String() == "" {
		t.Fatalf("empty String() for class %v", info.Class)
	}
	if vetutil.AllowBareGo(info) != tc.wantAllowBareGo {
		t.Fatalf("AllowBareGo=%v, want %v", !tc.wantAllowBareGo, tc.wantAllowBareGo)
	}
	if vetutil.AllowOSFSPrimitives(info) != tc.wantAllowOSFS {
		t.Fatalf("AllowOSFSPrimitives=%v, want %v", !tc.wantAllowOSFS, tc.wantAllowOSFS)
	}
	if vetutil.AllowSysExecEnv(info) != tc.wantAllowSys {
		t.Fatalf("AllowSysExecEnv=%v, want %v", !tc.wantAllowSys, tc.wantAllowSys)
	}
	if vetutil.AllowHookExec(info) != tc.wantAllowHook {
		t.Fatalf("AllowHookExec=%v, want %v", !tc.wantAllowHook, tc.wantAllowHook)
	}
	if vetutil.AllowContextValue(info) != tc.wantAllowCtx {
		t.Fatalf("AllowContextValue=%v, want %v", !tc.wantAllowCtx, tc.wantAllowCtx)
	}
	if vetutil.AllowSecretPlaintext(info) != tc.wantAllowSecret {
		t.Fatalf("AllowSecretPlaintext=%v, want %v", !tc.wantAllowSecret, tc.wantAllowSecret)
	}
	if vetutil.AllowNolint(info) != tc.wantAllowNolint {
		t.Fatalf("AllowNolint=%v, want %v", !tc.wantAllowNolint, tc.wantAllowNolint)
	}
}

func TestPkgClassHelpers(t *testing.T) {
	if !vetutil.IsRepoPackage(vetutil.RootModule) || !vetutil.IsRepoPackage(vetutil.RootModule+"/core/conc_test") {
		t.Fatal("IsRepoPackage should match RootModule and external test variants")
	}
	if vetutil.IsRepoPackage(vetutil.RootModule+"2/core/conc") || vetutil.IsRepoPackage("fmt") {
		t.Fatal("IsRepoPackage must not match unrelated packages")
	}
	if !vetutil.IsCorePackage(vetutil.CoreModule+"/conc") || !vetutil.IsCorePackage(vetutil.CoreModule+"/conc_test") {
		t.Fatal("IsCorePackage should match CoreModule packages")
	}
	if vetutil.IsCorePackage(vetutil.RootModule+"/internal/host/sys") || vetutil.IsCorePackage(vetutil.RootModule+"/core2/conc") {
		t.Fatal("IsCorePackage must not match non-core packages")
	}

	sub, ok := vetutil.PackageSubpath(vetutil.RootModule + "/core/osfs_test [" + vetutil.RootModule + "/core/osfs.test]")
	if !ok || sub != "core/osfs" {
		t.Fatalf("PackageSubpath got (%q, %v), want (\"core/osfs\", true)", sub, ok)
	}
	if sub, ok := vetutil.PackageSubpath(vetutil.RootModule); !ok || sub != "" {
		t.Fatalf("PackageSubpath(RootModule) got (%q, %v), want (\"\", true)", sub, ok)
	}
	if _, ok := vetutil.PackageSubpath("golang.org/x/tools/go/analysis"); ok {
		t.Fatal("PackageSubpath should return false for external package")
	}

	base, ext := vetutil.StripTestSuffix("_test")
	if base != "_test" || ext {
		t.Fatalf("StripTestSuffix(\"_test\") = (%q, %v), want (\"_test\", false)", base, ext)
	}
	if !vetutil.IsTestPackage(vetutil.RootModule+"/core/conc_test") ||
		!vetutil.IsTestPackage(vetutil.RootModule+"/core/conc.test") ||
		vetutil.IsTestPackage(vetutil.RootModule+"/core/conc ["+vetutil.RootModule+"/core/conc.test]") ||
		vetutil.IsTestPackage(vetutil.RootModule+"/core/conc") {
		t.Fatal("IsTestPackage mismatch")
	}

	if !vetutil.ClassCoreDomain.IsCore() || !vetutil.ClassCoreSim.IsCore() || vetutil.ClassRootLeaf.IsCore() || vetutil.ClassHost.IsCore() || vetutil.ClassUnknown.IsCore() {
		t.Fatal("PackageClass.IsCore mismatch")
	}
	if !vetutil.ClassCoreDomain.IsRepo() || !vetutil.ClassRootLeaf.IsRepo() || !vetutil.ClassScript.IsRepo() || vetutil.ClassStdlib.IsRepo() || vetutil.ClassUnknown.IsRepo() {
		t.Fatal("PackageClass.IsRepo mismatch")
	}
	if got := vetutil.ClassRootLeaf.String(); got != "internal/leaf" {
		t.Fatalf("ClassRootLeaf.String() = %q, want %q", got, "internal/leaf")
	}
}

func TestClassifyPassForgedTestPkgFailClosed(t *testing.T) {
	fset := token.NewFileSet()
	prodFile, err := parser.ParseFile(fset, "evil.go", "package conc_test\nfunc f() {}\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	forgedPass := &analysis.Pass{
		Fset:  fset,
		Pkg:   types.NewPackage(vetutil.RootModule+"/core/conc_test", "conc_test"),
		Files: []*ast.File{prodFile},
	}
	forgedInfo := vetutil.ClassifyPass(forgedPass)
	if forgedInfo.Class != vetutil.ClassUnknown || forgedInfo.IsExternalTest {
		t.Fatalf("forged prod _test package must resolve to ClassUnknown & !IsExternalTest, got %+v", forgedInfo)
	}

	testFile, err := parser.ParseFile(fset, "conc_test.go", "package conc_test\nfunc f() {}\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	legitExtPass := &analysis.Pass{
		Fset:  fset,
		Pkg:   types.NewPackage(vetutil.RootModule+"/core/conc_test", "conc_test"),
		Files: []*ast.File{testFile},
	}
	legitInfo := vetutil.ClassifyPass(legitExtPass)
	if legitInfo.Class != vetutil.ClassCoreConc || !legitInfo.IsExternalTest {
		t.Fatalf("legit external test package got %+v, want ClassCoreConc & IsExternalTest", legitInfo)
	}
}
