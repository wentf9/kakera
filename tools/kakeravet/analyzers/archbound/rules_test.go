package archbound

import (
	"testing"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
)

type importCase struct {
	name    string
	pkgPath string
	isTest  bool
	impPath string
	wantOK  bool
}

func runImportCases(t *testing.T, cases []importCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := vetutil.ClassifyPackage(tc.pkgPath)
			reason, ok := checkImportAllowed(src, tc.isTest, tc.impPath)
			if ok != tc.wantOK {
				t.Fatalf("checkImportAllowed(%s, test=%v, %s) = (%q, %v), want %v",
					tc.pkgPath, tc.isTest, tc.impPath, reason, ok, tc.wantOK)
			}
		})
	}
}

func TestCheckImportCGOBanAndFailClosed(t *testing.T) {
	const mod = vetutil.RootModule
	runImportCases(t, []importCase{
		{name: "cgo_denied_core_osfs", pkgPath: mod + "/core/osfs", impPath: "C", wantOK: false},
		{name: "cgo_denied_host_sys", pkgPath: mod + "/internal/host/sys", impPath: "C", wantOK: false},
		{name: "cgo_denied_host_sqlite", pkgPath: mod + "/internal/host/storage/sqlite", impPath: "C", wantOK: false},
		{name: "cgo_denied_cmd_test", pkgPath: mod + "/cmd/kakera", isTest: true, impPath: "C", wantOK: false},
		{name: "cgo_denied_tools", pkgPath: mod + "/tools/kakeravet/analyzers/archbound", impPath: "C", wantOK: false},
		{name: "cgo_denied_scripts", pkgPath: mod + "/scripts/ci", impPath: "C", wantOK: false},

		{name: "unregistered_src_core_mystery", pkgPath: mod + "/core/mystery", impPath: "errors", wantOK: false},
		{name: "unregistered_src_core_mystery_test_testing", pkgPath: mod + "/core/mystery", isTest: true, impPath: "testing", wantOK: false},
		{name: "unregistered_src_internal_rogue", pkgPath: mod + "/internal/rogue", impPath: "fmt", wantOK: false},
		{name: "unregistered_src_external_pkg", pkgPath: "example.com/rogue", impPath: "fmt", wantOK: false},
		{name: "unregistered_dst_from_cmd", pkgPath: mod + "/cmd/kakera", impPath: mod + "/internal/rogue", wantOK: false},
		{name: "unregistered_dst_from_engine", pkgPath: mod + "/core/engine", impPath: mod + "/core/mystery", wantOK: false},
		{name: "unregistered_dst_from_sim", pkgPath: mod + "/core/internal/sim", impPath: mod + "/core/mystery", wantOK: false},
		{name: "malformed_relative_import", pkgPath: mod + "/cmd/kakera", impPath: "./local", wantOK: false},

		{name: "global_ban_plugin_sys", pkgPath: mod + "/internal/host/sys", impPath: "plugin", wantOK: false},
		{name: "global_ban_runtime_cgo_osfs", pkgPath: mod + "/core/osfs", impPath: "runtime/cgo", wantOK: false},
		{name: "global_ban_ioutil_cmd", pkgPath: mod + "/cmd/kakera", impPath: "io/ioutil", wantOK: false},
		{name: "global_ban_syslog_sys", pkgPath: mod + "/internal/host/sys", impPath: "log/syslog", wantOK: false},
		{name: "global_ban_net_rpc_entry", pkgPath: mod + "/internal/entry/aria2rpc", impPath: "net/rpc", wantOK: false},
		{name: "global_ban_cgi_entry", pkgPath: mod + "/internal/entry/api", impPath: "net/http/cgi", wantOK: false},
		{name: "global_ban_fcgi_entry", pkgPath: mod + "/internal/entry/api", impPath: "net/http/fcgi", wantOK: false},
	})
}

func TestCheckImportCoreDomainPurity(t *testing.T) {
	const mod = vetutil.RootModule
	runImportCases(t, []importCase{
		{name: "algebraic_allows_json_v2", pkgPath: mod + "/core/domain/algebraic", impPath: "encoding/json/v2", wantOK: true},
		{name: "algebraic_allows_jsontext", pkgPath: mod + "/core/domain/algebraic", impPath: "encoding/json/jsontext", wantOK: true},
		{name: "algebraic_allows_encoding", pkgPath: mod + "/core/domain/algebraic", impPath: "encoding", wantOK: true},
		{name: "algebraic_allows_time", pkgPath: mod + "/core/domain/algebraic", impPath: "time", wantOK: true},
		{name: "task_allows_crypto_md5", pkgPath: mod + "/core/domain/task", impPath: "crypto/md5", wantOK: true},
		{name: "task_allows_crypto_sha1", pkgPath: mod + "/core/domain/task", impPath: "crypto/sha1", wantOK: true},
		{name: "task_allows_crypto_sha256", pkgPath: mod + "/core/domain/task", impPath: "crypto/sha256", wantOK: true},
		{name: "task_allows_crypto_sha512", pkgPath: mod + "/core/domain/task", impPath: "crypto/sha512", wantOK: true},
		{name: "option_allows_crypto_sha512", pkgPath: mod + "/core/domain/option", impPath: "crypto/sha512", wantOK: true},
		{name: "task_allows_base32", pkgPath: mod + "/core/domain/task", impPath: "encoding/base32", wantOK: true},
		{name: "task_allows_encoding_xml", pkgPath: mod + "/core/domain/task", impPath: "encoding/xml", wantOK: true},
		{name: "redact_allows_net_url", pkgPath: mod + "/core/domain/redact", impPath: "net/url", wantOK: true},
		{name: "interval_allows_binary", pkgPath: mod + "/core/domain/interval", impPath: "encoding/binary", wantOK: true},
		{name: "pathalg_allows_path", pkgPath: mod + "/core/domain/pathalg", impPath: "path", wantOK: true},
		{name: "option_allows_sync", pkgPath: mod + "/core/domain/option", impPath: "sync", wantOK: true},
		{name: "task_allows_sync_atomic", pkgPath: mod + "/core/domain/task", impPath: "sync/atomic", wantOK: true},
		{name: "secret_allows_sync_atomic", pkgPath: mod + "/core/domain/secret", impPath: "sync/atomic", wantOK: true},

		{name: "secret_denies_runtime_secret_prod", pkgPath: mod + "/core/domain/secret", impPath: "runtime/secret", wantOK: false},
		{name: "secret_denies_runtime_secret_test", pkgPath: mod + "/core/domain/secret_test", isTest: true, impPath: "runtime/secret", wantOK: false},
		{name: "secret_denies_runtime_prod", pkgPath: mod + "/core/domain/secret", impPath: "runtime", wantOK: false},
		{name: "secret_allows_crypto_subtle", pkgPath: mod + "/core/domain/secret", impPath: "crypto/subtle", wantOK: true},
		{name: "task_denies_runtime_secret", pkgPath: mod + "/core/domain/task", impPath: "runtime/secret", wantOK: false},
		{name: "task_denies_runtime_prod", pkgPath: mod + "/core/domain/task", impPath: "runtime", wantOK: false},
		{name: "algebraic_denies_runtime_secret", pkgPath: mod + "/core/domain/algebraic", impPath: "runtime/secret", wantOK: false},
		{name: "algebraic_denies_runtime_prod", pkgPath: mod + "/core/domain/algebraic", impPath: "runtime", wantOK: false},

		{name: "task_allows_algebraic", pkgPath: mod + "/core/domain/task", impPath: mod + "/core/domain/algebraic", wantOK: true},
		{name: "fsm_allows_task", pkgPath: mod + "/core/domain/fsm", impPath: mod + "/core/domain/task", wantOK: true},
		{name: "domain_denies_conc", pkgPath: mod + "/core/domain/fsm", impPath: mod + "/core/conc", wantOK: false},
		{name: "domain_denies_events", pkgPath: mod + "/core/domain/fsm", impPath: mod + "/core/events", wantOK: false},
		{name: "domain_denies_ports", pkgPath: mod + "/core/domain/task", impPath: mod + "/core/ports", wantOK: false},
		{name: "domain_prod_denies_goleak", pkgPath: mod + "/core/domain/secret", impPath: "go.uber.org/goleak", wantOK: false},
		{name: "domain_prod_denies_math_rand_v2", pkgPath: mod + "/core/domain/interval", impPath: "math/rand/v2", wantOK: false},
		{name: "domain_prod_denies_crypto_rand", pkgPath: mod + "/core/domain/task", impPath: "crypto/rand", wantOK: false},
		{name: "domain_prod_denies_context", pkgPath: mod + "/core/domain/task", impPath: "context", wantOK: false},
		{name: "domain_test_allows_conc", pkgPath: mod + "/core/domain/secret", isTest: true, impPath: mod + "/core/conc", wantOK: true},
		{name: "domain_test_allows_goleak", pkgPath: mod + "/core/domain/secret", isTest: true, impPath: "go.uber.org/goleak", wantOK: true},
		{name: "domain_test_allows_context", pkgPath: mod + "/core/domain/secret", isTest: true, impPath: "context", wantOK: true},
		{name: "domain_test_allows_math_rand_v2", pkgPath: mod + "/core/domain/interval", isTest: true, impPath: "math/rand/v2", wantOK: true},
		{name: "domain_test_allows_crypto_rand", pkgPath: mod + "/core/domain/task", isTest: true, impPath: "crypto/rand", wantOK: true},
		{name: "domain_test_allows_runtime", pkgPath: mod + "/core/domain/task", isTest: true, impPath: "runtime", wantOK: true},
		{name: "domain_test_denies_sim", pkgPath: mod + "/core/domain/fsm", isTest: true, impPath: mod + "/core/internal/sim", wantOK: false},
		{name: "domain_test_denies_os", pkgPath: mod + "/core/domain/pathalg", isTest: true, impPath: "os", wantOK: false},
		{name: "domain_ext_test_allows_self", pkgPath: mod + "/core/domain/task_test", isTest: true, impPath: mod + "/core/domain/task", wantOK: true},
		{name: "domain_test_allows_testing", pkgPath: mod + "/core/domain/task", isTest: true, impPath: "testing", wantOK: true},

		{name: "domain_denies_os", pkgPath: mod + "/core/domain/pathalg", impPath: "os", wantOK: false},
		{name: "domain_denies_filepath", pkgPath: mod + "/core/domain/pathalg", impPath: "path/filepath", wantOK: false},
		{name: "domain_denies_net", pkgPath: mod + "/core/domain/redact", impPath: "net", wantOK: false},
		{name: "domain_denies_net_http", pkgPath: mod + "/core/domain/redact", impPath: "net/http", wantOK: false},
		{name: "domain_denies_sql", pkgPath: mod + "/core/domain/task", impPath: "database/sql", wantOK: false},
		{name: "domain_denies_exec", pkgPath: mod + "/core/domain/task", impPath: "os/exec", wantOK: false},
		{name: "domain_denies_syscall", pkgPath: mod + "/core/domain/secret", impPath: "syscall", wantOK: false},
		{name: "domain_denies_unsafe", pkgPath: mod + "/core/domain/secret", impPath: "unsafe", wantOK: false},
		{name: "domain_denies_slog", pkgPath: mod + "/core/domain/fsm", impPath: "log/slog", wantOK: false},
		{name: "domain_denies_reflect", pkgPath: mod + "/core/domain/algebraic", impPath: "reflect", wantOK: false},
		{name: "domain_denies_external", pkgPath: mod + "/core/domain/pathalg", impPath: "golang.org/x/sys/unix", wantOK: false},
		{name: "domain_denies_x_time_rate", pkgPath: mod + "/core/domain/option", impPath: "golang.org/x/time/rate", wantOK: false},
	})
}

func TestCheckImportCoreLayerMatrix(t *testing.T) {
	const mod = vetutil.RootModule
	runImportCases(t, []importCase{
		{name: "conc_allows_runtime_debug", pkgPath: mod + "/core/conc", impPath: "runtime/debug", wantOK: true},
		{name: "conc_denies_domain", pkgPath: mod + "/core/conc", impPath: mod + "/core/domain/algebraic", wantOK: false},
		{name: "conc_denies_os", pkgPath: mod + "/core/conc", impPath: "os", wantOK: false},
		{name: "conc_prod_denies_math_rand_v2", pkgPath: mod + "/core/conc", impPath: "math/rand/v2", wantOK: false},
		{name: "conc_prod_denies_crypto_rand", pkgPath: mod + "/core/conc", impPath: "crypto/rand", wantOK: false},
		{name: "conc_prod_denies_goleak", pkgPath: mod + "/core/conc", impPath: "go.uber.org/goleak", wantOK: false},
		{name: "conc_test_allows_goleak", pkgPath: mod + "/core/conc", isTest: true, impPath: "go.uber.org/goleak", wantOK: true},
		{name: "conc_test_allows_math_rand_v2", pkgPath: mod + "/core/conc", isTest: true, impPath: "math/rand/v2", wantOK: true},
		{name: "conc_test_allows_crypto_rand", pkgPath: mod + "/core/conc", isTest: true, impPath: "crypto/rand", wantOK: true},
		{name: "conc_test_denies_os", pkgPath: mod + "/core/conc", isTest: true, impPath: "os", wantOK: false},
		{name: "conc_test_denies_sim", pkgPath: mod + "/core/conc", isTest: true, impPath: mod + "/core/internal/sim", wantOK: false},

		{name: "events_allows_domain", pkgPath: mod + "/core/events", impPath: mod + "/core/domain/task", wantOK: true},
		{name: "events_allows_conc", pkgPath: mod + "/core/events", impPath: mod + "/core/conc", wantOK: true},
		{name: "events_denies_ports", pkgPath: mod + "/core/events", impPath: mod + "/core/ports", wantOK: false},
		{name: "events_denies_os", pkgPath: mod + "/core/events", impPath: "os", wantOK: false},
		{name: "events_denies_net", pkgPath: mod + "/core/events", impPath: "net", wantOK: false},
		{name: "events_prod_denies_math_rand_v2", pkgPath: mod + "/core/events", impPath: "math/rand/v2", wantOK: false},
		{name: "events_test_allows_math_rand_v2", pkgPath: mod + "/core/events", isTest: true, impPath: "math/rand/v2", wantOK: true},
		{name: "events_test_allows_crypto_rand", pkgPath: mod + "/core/events", isTest: true, impPath: "crypto/rand", wantOK: true},
		{name: "events_test_denies_os", pkgPath: mod + "/core/events", isTest: true, impPath: "os", wantOK: false},

		{name: "ports_allows_domain", pkgPath: mod + "/core/ports", impPath: mod + "/core/domain/task", wantOK: true},
		{name: "ports_allows_events", pkgPath: mod + "/core/ports", impPath: mod + "/core/events", wantOK: true},
		{name: "ports_denies_conc_prod", pkgPath: mod + "/core/ports", impPath: mod + "/core/conc", wantOK: false},
		{name: "ports_denies_osfs", pkgPath: mod + "/core/ports", impPath: mod + "/core/osfs", wantOK: false},
		{name: "ports_denies_sql", pkgPath: mod + "/core/ports", impPath: "database/sql", wantOK: false},
		{name: "ports_denies_testing_prod", pkgPath: mod + "/core/ports", impPath: "testing", wantOK: false},
		{name: "tck_allows_ports_conc_events_goleak", pkgPath: mod + "/core/ports/tck", impPath: "go.uber.org/goleak", wantOK: true},
		{name: "tck_allows_conc", pkgPath: mod + "/core/ports/tck", impPath: mod + "/core/conc", wantOK: true},
		{name: "tck_allows_events", pkgPath: mod + "/core/ports/tck", impPath: mod + "/core/events", wantOK: true},
		{name: "tck_allows_foundation_limiter", pkgPath: mod + "/core/ports/tck", impPath: mod + "/core/internal/foundation/limiter", wantOK: true},
		{name: "tck_allows_foundation_actor", pkgPath: mod + "/core/ports/tck", impPath: mod + "/core/internal/foundation/actor", wantOK: true},
		{name: "tck_denies_osfs", pkgPath: mod + "/core/ports/tck", impPath: mod + "/core/osfs", wantOK: false},
		{name: "tck_denies_engine", pkgPath: mod + "/core/ports/tck", impPath: mod + "/core/engine", wantOK: false},

		{name: "osfs_allows_domain", pkgPath: mod + "/core/osfs", impPath: mod + "/core/domain/pathalg", wantOK: true},
		{name: "osfs_allows_ports", pkgPath: mod + "/core/osfs", impPath: mod + "/core/ports", wantOK: true},
		{name: "osfs_allows_xsys_unix", pkgPath: mod + "/core/osfs", impPath: "golang.org/x/sys/unix", wantOK: true},
		{name: "osfs_allows_xsys_windows", pkgPath: mod + "/core/osfs", impPath: "golang.org/x/sys/windows", wantOK: true},
		{name: "osfs_allows_os_syscall_unsafe", pkgPath: mod + "/core/osfs", impPath: "os", wantOK: true},
		{name: "osfs_allows_unsafe_win_acl", pkgPath: mod + "/core/osfs", impPath: "unsafe", wantOK: true},
		{name: "osfs_denies_net", pkgPath: mod + "/core/osfs", impPath: "net", wantOK: false},
		{name: "osfs_denies_net_http", pkgPath: mod + "/core/osfs", impPath: "net/http", wantOK: false},
		{name: "osfs_denies_exec", pkgPath: mod + "/core/osfs", impPath: "os/exec", wantOK: false},
		{name: "osfs_denies_sql", pkgPath: mod + "/core/osfs", impPath: "database/sql", wantOK: false},
		{name: "osfs_denies_conc_prod", pkgPath: mod + "/core/osfs", impPath: mod + "/core/conc", wantOK: false},
		{name: "osfs_test_allows_tck", pkgPath: mod + "/core/osfs_test", isTest: true, impPath: mod + "/core/ports/tck", wantOK: true},
		{name: "osfs_test_allows_goleak", pkgPath: mod + "/core/osfs_test", isTest: true, impPath: "go.uber.org/goleak", wantOK: true},

		{name: "foundation_allows_domain", pkgPath: mod + "/core/internal/foundation/limiter", impPath: mod + "/core/domain/task", wantOK: true},
		{name: "foundation_allows_conc", pkgPath: mod + "/core/internal/foundation/actor", impPath: mod + "/core/conc", wantOK: true},
		{name: "foundation_allows_ports", pkgPath: mod + "/core/internal/foundation/limiter", impPath: mod + "/core/ports", wantOK: true},
		{name: "foundation_denies_events", pkgPath: mod + "/core/internal/foundation/actor", impPath: mod + "/core/events", wantOK: false},
		{name: "foundation_prod_denies_tck", pkgPath: mod + "/core/internal/foundation/limiter", impPath: mod + "/core/ports/tck", wantOK: false},
		{name: "foundation_denies_kernel", pkgPath: mod + "/core/internal/foundation/actor", impPath: mod + "/core/internal/scheduler", wantOK: false},
		{name: "foundation_denies_os", pkgPath: mod + "/core/internal/foundation/limiter", impPath: "os", wantOK: false},
		{name: "foundation_prod_denies_math_rand_v2", pkgPath: mod + "/core/internal/foundation/limiter", impPath: "math/rand/v2", wantOK: false},
		{name: "foundation_test_allows_math_rand_v2", pkgPath: mod + "/core/internal/foundation/limiter", isTest: true, impPath: "math/rand/v2", wantOK: true},
		{name: "foundation_test_allows_crypto_rand", pkgPath: mod + "/core/internal/foundation/actor", isTest: true, impPath: "crypto/rand", wantOK: true},
		{name: "foundation_test_denies_os", pkgPath: mod + "/core/internal/foundation/actor", isTest: true, impPath: "os", wantOK: false},

		{name: "kernel_allows_foundation", pkgPath: mod + "/core/internal/scheduler", impPath: mod + "/core/internal/foundation/actor", wantOK: true},
		{name: "kernel_allows_events", pkgPath: mod + "/core/internal/rangesteal", impPath: mod + "/core/events", wantOK: true},
		{name: "kernel_allows_ports", pkgPath: mod + "/core/internal/rangesteal", impPath: mod + "/core/ports", wantOK: true},
		{name: "kernel_allows_net_url", pkgPath: mod + "/core/internal/rangesteal", impPath: "net/url", wantOK: true},
		{name: "kernel_denies_osfs", pkgPath: mod + "/core/internal/scheduler", impPath: mod + "/core/osfs", wantOK: false},
		{name: "kernel_denies_engine", pkgPath: mod + "/core/internal/scheduler", impPath: mod + "/core/engine", wantOK: false},
		{name: "kernel_denies_net_http", pkgPath: mod + "/core/internal/rangesteal", impPath: "net/http", wantOK: false},
		{name: "kernel_denies_x_time_rate", pkgPath: mod + "/core/internal/scheduler", impPath: "golang.org/x/time/rate", wantOK: false},
		{name: "kernel_test_allows_sim", pkgPath: mod + "/core/internal/rangesteal", isTest: true, impPath: mod + "/core/internal/sim", wantOK: true},

		{name: "engine_allows_kernel", pkgPath: mod + "/core/engine", impPath: mod + "/core/internal/scheduler", wantOK: true},
		{name: "engine_allows_assembly", pkgPath: mod + "/core/engine", impPath: mod + "/core/engine/internal/assembly", wantOK: true},
		{name: "engine_denies_osfs", pkgPath: mod + "/core/engine", impPath: mod + "/core/osfs", wantOK: false},
		{name: "engine_denies_tck_prod", pkgPath: mod + "/core/engine", impPath: mod + "/core/ports/tck", wantOK: false},
		{name: "engine_denies_sim_prod", pkgPath: mod + "/core/engine", impPath: mod + "/core/internal/sim", wantOK: false},
		{name: "engine_denies_host", pkgPath: mod + "/core/engine", impPath: mod + "/internal/host/storage/sqlite", wantOK: false},
		{name: "engine_test_allows_sim", pkgPath: mod + "/core/engine", isTest: true, impPath: mod + "/core/internal/sim", wantOK: true},
		{name: "engine_test_allows_tck", pkgPath: mod + "/core/engine", isTest: true, impPath: mod + "/core/ports/tck", wantOK: true},

		{name: "sim_allows_synctest", pkgPath: mod + "/core/internal/sim", impPath: "testing/synctest", wantOK: true},
		{name: "sim_allows_engine", pkgPath: mod + "/core/internal/sim", impPath: mod + "/core/engine", wantOK: true},
		{name: "sim_allows_tck", pkgPath: mod + "/core/internal/sim", impPath: mod + "/core/ports/tck", wantOK: true},
		{name: "sim_allows_goleak", pkgPath: mod + "/core/internal/sim", impPath: "go.uber.org/goleak", wantOK: true},
		{name: "sim_denies_host", pkgPath: mod + "/core/internal/sim", impPath: mod + "/internal/host/sys", wantOK: false},
		{name: "sim_denies_os_prod", pkgPath: mod + "/core/internal/sim", impPath: "os", wantOK: false},
	})
}

func TestCheckImportEntryHostCmdTestToolScripts(t *testing.T) {
	const mod = vetutil.RootModule
	runImportCases(t, []importCase{
		{name: "entry_aria2rpc_allows_engine", pkgPath: mod + "/internal/entry/aria2rpc", impPath: mod + "/core/engine", wantOK: true},
		{name: "entry_aria2rpc_allows_events", pkgPath: mod + "/internal/entry/aria2rpc", impPath: mod + "/core/events", wantOK: true},
		{name: "entry_aria2rpc_allows_domain", pkgPath: mod + "/internal/entry/aria2rpc", impPath: mod + "/core/domain/task", wantOK: true},
		{name: "entry_aria2rpc_allows_conc", pkgPath: mod + "/internal/entry/aria2rpc", impPath: mod + "/core/conc", wantOK: true},
		{name: "entry_aria2rpc_allows_websocket", pkgPath: mod + "/internal/entry/aria2rpc", impPath: "github.com/coder/websocket", wantOK: true},
		{name: "entry_aria2rpc_allows_websocket_subpkg", pkgPath: mod + "/internal/entry/aria2rpc", impPath: "github.com/coder/websocket/wsjson", wantOK: true},
		{name: "entry_aria2rpc_allows_tls", pkgPath: mod + "/internal/entry/aria2rpc", impPath: "crypto/tls", wantOK: true},
		{name: "entry_aria2rpc_denies_host_sqlite", pkgPath: mod + "/internal/entry/aria2rpc", impPath: mod + "/internal/host/storage/sqlite", wantOK: false},
		{name: "entry_aria2rpc_denies_host_config", pkgPath: mod + "/internal/entry/aria2rpc", impPath: mod + "/internal/host/config", wantOK: false},
		{name: "entry_aria2rpc_denies_ports", pkgPath: mod + "/internal/entry/aria2rpc", impPath: mod + "/core/ports", wantOK: false},
		{name: "entry_aria2rpc_denies_osfs", pkgPath: mod + "/internal/entry/aria2rpc", impPath: mod + "/core/osfs", wantOK: false},
		{name: "entry_aria2rpc_denies_assembly", pkgPath: mod + "/internal/entry/aria2rpc", impPath: mod + "/core/engine/internal/assembly", wantOK: false},
		{name: "entry_aria2rpc_denies_bubbletea", pkgPath: mod + "/internal/entry/aria2rpc", impPath: "charm.land/bubbletea/v2", wantOK: false},
		{name: "entry_aria2rpc_denies_x_time_rate", pkgPath: mod + "/internal/entry/aria2rpc", impPath: "golang.org/x/time/rate", wantOK: false},
		{name: "entry_aria2rpc_denies_os_prod", pkgPath: mod + "/internal/entry/aria2rpc", impPath: "os", wantOK: false},

		{name: "entry_webui_allows_embed", pkgPath: mod + "/internal/entry/webui", impPath: "embed", wantOK: true},
		{name: "entry_cli_denies_embed", pkgPath: mod + "/internal/entry/cli", impPath: "embed", wantOK: false},
		{name: "entry_cli_allows_termstyle", pkgPath: mod + "/internal/entry/cli", impPath: mod + "/internal/termstyle", wantOK: true},
		{name: "entry_cli_denies_host_sys", pkgPath: mod + "/internal/entry/cli", impPath: mod + "/internal/host/sys", wantOK: false},
		{name: "entry_cli_denies_websocket", pkgPath: mod + "/internal/entry/cli", impPath: "github.com/coder/websocket", wantOK: false},
		{name: "entry_tui_allows_bubbletea", pkgPath: mod + "/internal/entry/tui", impPath: "charm.land/bubbletea/v2", wantOK: true},
		{name: "entry_tui_allows_lipgloss", pkgPath: mod + "/internal/entry/tui", impPath: "charm.land/lipgloss/v2", wantOK: true},
		{name: "entry_tui_denies_yaml", pkgPath: mod + "/internal/entry/tui", impPath: "go.yaml.in/yaml/v3", wantOK: false},
		{name: "entry_api_allows_pprof", pkgPath: mod + "/internal/entry/api", impPath: "net/http/pprof", wantOK: true},
		{name: "entry_api_allows_tls", pkgPath: mod + "/internal/entry/api", impPath: "crypto/tls", wantOK: true},
		{name: "entry_api_denies_websocket", pkgPath: mod + "/internal/entry/api", impPath: "github.com/coder/websocket", wantOK: false},
		{name: "entry_compat_allows_engine", pkgPath: mod + "/internal/entry/compat", impPath: mod + "/core/engine", wantOK: true},
		{name: "entry_compat_denies_host_config", pkgPath: mod + "/internal/entry/compat", impPath: mod + "/internal/host/config", wantOK: false},
		{name: "entry_compat_denies_tls", pkgPath: mod + "/internal/entry/compat", impPath: "crypto/tls", wantOK: false},
		{name: "entry_qbittorrent_allows_compat", pkgPath: mod + "/internal/entry/qbittorrent", impPath: mod + "/internal/entry/compat", wantOK: true},
		{name: "entry_qbittorrent_allows_engine", pkgPath: mod + "/internal/entry/qbittorrent", impPath: mod + "/core/engine", wantOK: true},
		{name: "entry_qbittorrent_denies_os", pkgPath: mod + "/internal/entry/qbittorrent", impPath: "os", wantOK: false},
		{name: "entry_qbittorrent_denies_embed", pkgPath: mod + "/internal/entry/qbittorrent", impPath: "embed", wantOK: false},
		{name: "entry_transmission_allows_compat", pkgPath: mod + "/internal/entry/transmission", impPath: mod + "/internal/entry/compat", wantOK: true},
		{name: "entry_transmission_allows_engine", pkgPath: mod + "/internal/entry/transmission", impPath: mod + "/core/engine", wantOK: true},
		{name: "entry_transmission_denies_host_bt", pkgPath: mod + "/internal/entry/transmission", impPath: mod + "/internal/host/engine/bt", wantOK: false},
		{name: "entry_transmission_denies_websocket", pkgPath: mod + "/internal/entry/transmission", impPath: "github.com/coder/websocket", wantOK: false},

		{name: "termstyle_allows_strings", pkgPath: mod + "/internal/termstyle", impPath: "strings", wantOK: true},
		{name: "termstyle_allows_domain", pkgPath: mod + "/internal/termstyle", impPath: mod + "/core/domain/redact", wantOK: true},
		{name: "termstyle_denies_engine", pkgPath: mod + "/internal/termstyle", impPath: mod + "/core/engine", wantOK: false},
		{name: "termstyle_denies_os", pkgPath: mod + "/internal/termstyle", impPath: "os", wantOK: false},
		{name: "termstyle_denies_lipgloss", pkgPath: mod + "/internal/termstyle", impPath: "charm.land/lipgloss/v2", wantOK: false},
		{name: "termstyle_test_denies_goleak", pkgPath: mod + "/internal/termstyle", isTest: true, impPath: "go.uber.org/goleak", wantOK: false},

		{name: "host_sqlite_allows_modernc", pkgPath: mod + "/internal/host/storage/sqlite", impPath: "modernc.org/sqlite", wantOK: true},
		{name: "host_sqlite_allows_sql", pkgPath: mod + "/internal/host/storage/sqlite", impPath: "database/sql", wantOK: true},
		{name: "host_sqlite_allows_embed", pkgPath: mod + "/internal/host/storage/sqlite", impPath: "embed", wantOK: true},
		{name: "host_sqlite_allows_osfs", pkgPath: mod + "/internal/host/storage/sqlite", impPath: mod + "/core/osfs", wantOK: true},
		{name: "host_sqlite_denies_yaml", pkgPath: mod + "/internal/host/storage/sqlite", impPath: "go.yaml.in/yaml/v3", wantOK: false},
		{name: "host_sqlite_denies_engine", pkgPath: mod + "/internal/host/storage/sqlite", impPath: mod + "/core/engine", wantOK: false},
		{name: "host_sqlite_denies_entry", pkgPath: mod + "/internal/host/storage/sqlite", impPath: mod + "/internal/entry/aria2rpc", wantOK: false},
		{name: "host_sqlite_test_allows_tck", pkgPath: mod + "/internal/host/storage/sqlite", isTest: true, impPath: mod + "/core/ports/tck", wantOK: true},
		{name: "host_sqlite_test_allows_goleak", pkgPath: mod + "/internal/host/storage/sqlite", isTest: true, impPath: "go.uber.org/goleak", wantOK: true},

		{name: "host_config_allows_yaml", pkgPath: mod + "/internal/host/config", impPath: "go.yaml.in/yaml/v3", wantOK: true},
		{name: "host_config_denies_sqlite_ext", pkgPath: mod + "/internal/host/config", impPath: "modernc.org/sqlite", wantOK: false},
		{name: "host_config_denies_sqlite_pkg", pkgPath: mod + "/internal/host/config", impPath: mod + "/internal/host/storage/sqlite", wantOK: false},
		{name: "host_config_denies_sql_stdlib", pkgPath: mod + "/internal/host/config", impPath: "database/sql", wantOK: false},
		{name: "host_config_denies_bt_pkg", pkgPath: mod + "/internal/host/config", impPath: mod + "/internal/host/engine/bt", wantOK: false},
		{name: "host_config_denies_extproto_pkg", pkgPath: mod + "/internal/host/config", impPath: mod + "/internal/host/engine/extproto", wantOK: false},

		{name: "host_bt_allows_torrent", pkgPath: mod + "/internal/host/engine/bt", impPath: "github.com/anacrolix/torrent", wantOK: true},
		{name: "host_bt_allows_torrent_subpkg", pkgPath: mod + "/internal/host/engine/bt", impPath: "github.com/anacrolix/torrent/metainfo", wantOK: true},
		{name: "host_bt_allows_x_time_rate", pkgPath: mod + "/internal/host/engine/bt", impPath: "golang.org/x/time/rate", wantOK: true},
		{name: "host_bt_denies_x_time_rate_subpkg", pkgPath: mod + "/internal/host/engine/bt", impPath: "golang.org/x/time/rate/sub", wantOK: false},
		{name: "host_bt_denies_x_time_other", pkgPath: mod + "/internal/host/engine/bt", impPath: "golang.org/x/time/other", wantOK: false},
		{name: "host_bt_denies_quic", pkgPath: mod + "/internal/host/engine/bt", impPath: "github.com/quic-go/quic-go", wantOK: false},
		{name: "host_bt_denies_registry", pkgPath: mod + "/internal/host/engine/bt", impPath: mod + "/internal/host/engine", wantOK: false},

		{name: "host_http_allows_quic", pkgPath: mod + "/internal/host/engine/http", impPath: "github.com/quic-go/quic-go", wantOK: true},
		{name: "host_http_allows_quic_http3", pkgPath: mod + "/internal/host/engine/http", impPath: "github.com/quic-go/quic-go/http3", wantOK: true},
		{name: "host_http_allows_net_http", pkgPath: mod + "/internal/host/engine/http", impPath: "net/http", wantOK: true},
		{name: "host_http_denies_torrent", pkgPath: mod + "/internal/host/engine/http", impPath: "github.com/anacrolix/torrent", wantOK: false},
		{name: "host_http_denies_ssh", pkgPath: mod + "/internal/host/engine/http", impPath: "golang.org/x/crypto/ssh", wantOK: false},
		{name: "host_http_denies_x_time_rate", pkgPath: mod + "/internal/host/engine/http", impPath: "golang.org/x/time/rate", wantOK: false},

		{name: "host_extproto_allows_ssh", pkgPath: mod + "/internal/host/engine/extproto", impPath: "golang.org/x/crypto/ssh", wantOK: true},
		{name: "host_extproto_allows_ssh_subpkg", pkgPath: mod + "/internal/host/engine/extproto", impPath: "golang.org/x/crypto/ssh/knownhosts", wantOK: true},
		{name: "host_extproto_allows_net_http", pkgPath: mod + "/internal/host/engine/extproto", impPath: "net/http", wantOK: true},
		{name: "host_extproto_allows_tls", pkgPath: mod + "/internal/host/engine/extproto", impPath: "crypto/tls", wantOK: true},
		{name: "host_extproto_denies_other_xcrypto", pkgPath: mod + "/internal/host/engine/extproto", impPath: "golang.org/x/crypto/bcrypt", wantOK: false},
		{name: "host_extproto_denies_quic", pkgPath: mod + "/internal/host/engine/extproto", impPath: "github.com/quic-go/quic-go", wantOK: false},
		{name: "host_extproto_denies_x_time_rate", pkgPath: mod + "/internal/host/engine/extproto", impPath: "golang.org/x/time/rate", wantOK: false},
		{name: "host_extproto_denies_registry", pkgPath: mod + "/internal/host/engine/extproto", impPath: mod + "/internal/host/engine", wantOK: false},
		{name: "host_extproto_denies_os", pkgPath: mod + "/internal/host/engine/extproto", impPath: "os", wantOK: false},

		{name: "host_registry_allows_http", pkgPath: mod + "/internal/host/engine", impPath: mod + "/internal/host/engine/http", wantOK: true},
		{name: "host_registry_allows_bt", pkgPath: mod + "/internal/host/engine", impPath: mod + "/internal/host/engine/bt", wantOK: true},
		{name: "host_registry_allows_hls", pkgPath: mod + "/internal/host/engine", impPath: mod + "/internal/host/engine/hls", wantOK: true},
		{name: "host_registry_allows_dash", pkgPath: mod + "/internal/host/engine", impPath: mod + "/internal/host/engine/dash", wantOK: true},
		{name: "host_registry_allows_extproto", pkgPath: mod + "/internal/host/engine", impPath: mod + "/internal/host/engine/extproto", wantOK: true},
		{name: "host_registry_denies_external", pkgPath: mod + "/internal/host/engine", impPath: "github.com/quic-go/quic-go", wantOK: false},

		{name: "host_httpauth_allows_secret", pkgPath: mod + "/internal/host/httpauth", impPath: mod + "/core/domain/secret", wantOK: true},
		{name: "host_httpauth_allows_ports", pkgPath: mod + "/internal/host/httpauth", impPath: mod + "/core/ports", wantOK: true},
		{name: "host_httpauth_denies_os", pkgPath: mod + "/internal/host/httpauth", impPath: "os", wantOK: false},
		{name: "host_httpauth_denies_filepath", pkgPath: mod + "/internal/host/httpauth", impPath: "path/filepath", wantOK: false},
		{name: "host_httpauth_denies_net_http", pkgPath: mod + "/internal/host/httpauth", impPath: "net/http", wantOK: false},
		{name: "host_http_allows_httpauth", pkgPath: mod + "/internal/host/engine/http", impPath: mod + "/internal/host/httpauth", wantOK: true},
		{name: "host_extproto_allows_httpauth", pkgPath: mod + "/internal/host/engine/extproto", impPath: mod + "/internal/host/httpauth", wantOK: true},

		{name: "host_dash_allows_net_http", pkgPath: mod + "/internal/host/engine/dash", impPath: "net/http", wantOK: true},
		{name: "host_dash_allows_encoding_xml", pkgPath: mod + "/internal/host/engine/dash", impPath: "encoding/xml", wantOK: true},
		{name: "host_dash_allows_httpauth", pkgPath: mod + "/internal/host/engine/dash", impPath: mod + "/internal/host/httpauth", wantOK: true},
		{name: "host_dash_denies_registry", pkgPath: mod + "/internal/host/engine/dash", impPath: mod + "/internal/host/engine", wantOK: false},
		{name: "host_dash_denies_os", pkgPath: mod + "/internal/host/engine/dash", impPath: "os", wantOK: false},
		{name: "host_dash_denies_external", pkgPath: mod + "/internal/host/engine/dash", impPath: "github.com/quic-go/quic-go", wantOK: false},

		{name: "host_sys_allows_os_signal", pkgPath: mod + "/internal/host/sys", impPath: "os/signal", wantOK: true},
		{name: "host_sys_allows_syscall", pkgPath: mod + "/internal/host/sys", impPath: "syscall", wantOK: true},
		{name: "host_sys_denies_external", pkgPath: mod + "/internal/host/sys", impPath: "golang.org/x/sys/unix", wantOK: false},
		{name: "host_sys_denies_other_host", pkgPath: mod + "/internal/host/sys", impPath: mod + "/internal/host/disk", wantOK: false},

		{name: "host_hook_allows_exec", pkgPath: mod + "/internal/host/hook", impPath: "os/exec", wantOK: true},
		{name: "host_hook_allows_http", pkgPath: mod + "/internal/host/hook", impPath: "net/http", wantOK: true},
		{name: "host_hook_denies_external", pkgPath: mod + "/internal/host/hook", impPath: "go.yaml.in/yaml/v3", wantOK: false},

		{name: "host_automation_allows_net_http", pkgPath: mod + "/internal/host/automation", impPath: "net/http", wantOK: true},
		{name: "host_automation_allows_net_url", pkgPath: mod + "/internal/host/automation", impPath: "net/url", wantOK: true},
		{name: "host_automation_allows_encoding_xml", pkgPath: mod + "/internal/host/automation", impPath: "encoding/xml", wantOK: true},
		{name: "host_automation_allows_regexp", pkgPath: mod + "/internal/host/automation", impPath: "regexp", wantOK: true},
		{name: "host_automation_allows_io_fs", pkgPath: mod + "/internal/host/automation", impPath: "io/fs", wantOK: true},
		{name: "host_automation_allows_domain_redact", pkgPath: mod + "/internal/host/automation", impPath: mod + "/core/domain/redact", wantOK: true},
		{name: "host_automation_allows_domain_secret", pkgPath: mod + "/internal/host/automation", impPath: mod + "/core/domain/secret", wantOK: true},
		{name: "host_automation_allows_conc", pkgPath: mod + "/internal/host/automation", impPath: mod + "/core/conc", wantOK: true},
		{name: "host_automation_allows_events", pkgPath: mod + "/internal/host/automation", impPath: mod + "/core/events", wantOK: true},
		{name: "host_automation_allows_ports", pkgPath: mod + "/internal/host/automation", impPath: mod + "/core/ports", wantOK: true},
		{name: "host_automation_allows_osfs", pkgPath: mod + "/internal/host/automation", impPath: mod + "/core/osfs", wantOK: true},
		{name: "host_automation_denies_raw_net", pkgPath: mod + "/internal/host/automation", impPath: "net", wantOK: false},
		{name: "host_automation_denies_tls", pkgPath: mod + "/internal/host/automation", impPath: "crypto/tls", wantOK: false},
		{name: "host_automation_denies_pprof", pkgPath: mod + "/internal/host/automation", impPath: "net/http/pprof", wantOK: false},
		{name: "host_automation_denies_httptest_prod", pkgPath: mod + "/internal/host/automation", impPath: "net/http/httptest", wantOK: false},
		{name: "host_automation_denies_cookiejar_prod", pkgPath: mod + "/internal/host/automation", impPath: "net/http/cookiejar", wantOK: false},
		{name: "host_automation_denies_os_prod", pkgPath: mod + "/internal/host/automation", impPath: "os", wantOK: false},
		{name: "host_automation_denies_exec_prod", pkgPath: mod + "/internal/host/automation", impPath: "os/exec", wantOK: false},
		{name: "host_automation_denies_syscall_prod", pkgPath: mod + "/internal/host/automation", impPath: "syscall", wantOK: false},
		{name: "host_automation_denies_filepath_prod", pkgPath: mod + "/internal/host/automation", impPath: "path/filepath", wantOK: false},
		{name: "host_automation_denies_sql", pkgPath: mod + "/internal/host/automation", impPath: "database/sql", wantOK: false},
		{name: "host_automation_denies_embed", pkgPath: mod + "/internal/host/automation", impPath: "embed", wantOK: false},
		{name: "host_automation_denies_sqlite_pkg", pkgPath: mod + "/internal/host/automation", impPath: mod + "/internal/host/storage/sqlite", wantOK: false},
		{name: "host_automation_denies_http_driver", pkgPath: mod + "/internal/host/automation", impPath: mod + "/internal/host/engine/http", wantOK: false},
		{name: "host_automation_denies_bt_driver", pkgPath: mod + "/internal/host/automation", impPath: mod + "/internal/host/engine/bt", wantOK: false},
		{name: "host_automation_denies_hls_driver", pkgPath: mod + "/internal/host/automation", impPath: mod + "/internal/host/engine/hls", wantOK: false},
		{name: "host_automation_denies_dash_driver", pkgPath: mod + "/internal/host/automation", impPath: mod + "/internal/host/engine/dash", wantOK: false},
		{name: "host_automation_denies_extproto_driver", pkgPath: mod + "/internal/host/automation", impPath: mod + "/internal/host/engine/extproto", wantOK: false},
		{name: "host_automation_denies_core_engine", pkgPath: mod + "/internal/host/automation", impPath: mod + "/core/engine", wantOK: false},
		{name: "host_automation_denies_entry_api", pkgPath: mod + "/internal/host/automation", impPath: mod + "/internal/entry/api", wantOK: false},
		{name: "host_automation_denies_external_yaml", pkgPath: mod + "/internal/host/automation", impPath: "go.yaml.in/yaml/v3", wantOK: false},
		{name: "host_automation_denies_external_sqlite", pkgPath: mod + "/internal/host/automation", impPath: "modernc.org/sqlite", wantOK: false},
		{name: "host_automation_test_allows_httptest", pkgPath: mod + "/internal/host/automation", isTest: true, impPath: "net/http/httptest", wantOK: true},
		{name: "host_automation_test_allows_goleak", pkgPath: mod + "/internal/host/automation", isTest: true, impPath: "go.uber.org/goleak", wantOK: true},
		{name: "host_automation_test_allows_tck", pkgPath: mod + "/internal/host/automation", isTest: true, impPath: mod + "/core/ports/tck", wantOK: true},
		{name: "cmd_allows_host_automation", pkgPath: mod + "/cmd/kakera", impPath: mod + "/internal/host/automation", wantOK: true},
		{name: "entry_api_denies_host_automation", pkgPath: mod + "/internal/entry/api", impPath: mod + "/internal/host/automation", wantOK: false},
		{name: "host_sys_denies_host_automation", pkgPath: mod + "/internal/host/sys", impPath: mod + "/internal/host/automation", wantOK: false},

		{name: "host_disk_allows_ports", pkgPath: mod + "/internal/host/disk", impPath: mod + "/core/ports", wantOK: true},
		{name: "host_disk_denies_os_prod", pkgPath: mod + "/internal/host/disk", impPath: "os", wantOK: false},
		{name: "host_disk_denies_http_prod", pkgPath: mod + "/internal/host/disk", impPath: "net/http", wantOK: false},
		{name: "host_disk_denies_external", pkgPath: mod + "/internal/host/disk", impPath: "modernc.org/sqlite", wantOK: false},

		{name: "cmd_allows_entry", pkgPath: mod + "/cmd/kakera", impPath: mod + "/internal/entry/aria2rpc", wantOK: true},
		{name: "cmd_allows_host", pkgPath: mod + "/cmd/kakera", impPath: mod + "/internal/host/storage/sqlite", wantOK: true},
		{name: "cmd_allows_engine", pkgPath: mod + "/cmd/kakera", impPath: mod + "/core/engine", wantOK: true},
		{name: "cmd_allows_osfs", pkgPath: mod + "/cmd/kakera", impPath: mod + "/core/osfs", wantOK: true},
		{name: "cmd_allows_os_signal", pkgPath: mod + "/cmd/kakera", impPath: "os/signal", wantOK: true},
		{name: "cmd_denies_tck_prod", pkgPath: mod + "/cmd/kakera", impPath: mod + "/core/ports/tck", wantOK: false},
		{name: "cmd_test_allows_tck", pkgPath: mod + "/cmd/kakera", isTest: true, impPath: mod + "/core/ports/tck", wantOK: true},
		{name: "cmd_test_allows_goleak", pkgPath: mod + "/cmd/kakera", isTest: true, impPath: "go.uber.org/goleak", wantOK: true},
		{name: "cmd_test_allows_exec", pkgPath: mod + "/cmd/kakera", isTest: true, impPath: "os/exec", wantOK: true},
		{name: "cmd_prod_denies_exec", pkgPath: mod + "/cmd/kakera", impPath: "os/exec", wantOK: false},
		{name: "cmd_prod_denies_external", pkgPath: mod + "/cmd/kakera", impPath: "modernc.org/sqlite", wantOK: false},
		{name: "cmd_prod_denies_x_time_rate", pkgPath: mod + "/cmd/kakera", impPath: "golang.org/x/time/rate", wantOK: false},
		{name: "cmd_denies_tools", pkgPath: mod + "/cmd/kakera", impPath: mod + "/tools/kakeravet/internal/vetutil", wantOK: false},

		{name: "test_conformance_allows_entry", pkgPath: mod + "/test/conformance", impPath: mod + "/internal/entry/aria2rpc", wantOK: true},
		{name: "test_conformance_allows_host", pkgPath: mod + "/test/conformance", impPath: mod + "/internal/host/storage/sqlite", wantOK: true},
		{name: "test_conformance_allows_goleak", pkgPath: mod + "/test/conformance", impPath: "go.uber.org/goleak", wantOK: true},
		{name: "test_conformance_allows_websocket", pkgPath: mod + "/test/conformance", impPath: "github.com/coder/websocket", wantOK: true},
		{name: "test_conformance_allows_ssh", pkgPath: mod + "/test/conformance", impPath: "golang.org/x/crypto/ssh", wantOK: true},
		{name: "test_conformance_denies_other_xcrypto", pkgPath: mod + "/test/conformance", impPath: "golang.org/x/crypto/bcrypt", wantOK: false},
		{name: "test_conformance_denies_tools", pkgPath: mod + "/test/conformance", impPath: mod + "/tools/kakeravet/internal/vetutil", wantOK: false},

		{name: "tool_allows_x_tools", pkgPath: mod + "/tools/kakeravet/analyzers/archbound", impPath: "golang.org/x/tools/go/analysis", wantOK: true},
		{name: "tool_allows_reflect", pkgPath: mod + "/tools/kakeravet/internal/vetutil", impPath: "reflect", wantOK: true},
		{name: "tool_allows_self_tree", pkgPath: mod + "/tools/kakeravet/analyzers/archbound", impPath: mod + "/tools/kakeravet/internal/vetutil", wantOK: true},
		{name: "tool_denies_core", pkgPath: mod + "/tools/kakeravet/analyzers/archbound", impPath: mod + "/core/conc", wantOK: false},
		{name: "tool_denies_net", pkgPath: mod + "/tools/kakeravet/analyzers/archbound", impPath: "net/http", wantOK: false},
		{name: "tool_denies_exec", pkgPath: mod + "/tools/kakeravet/analyzers/archbound", impPath: "os/exec", wantOK: false},
		{name: "tool_denies_unsafe", pkgPath: mod + "/tools/kakeravet/analyzers/archbound", impPath: "unsafe", wantOK: false},
		{name: "tool_denies_other_external", pkgPath: mod + "/tools/kakeravet/analyzers/archbound", impPath: "go.yaml.in/yaml/v3", wantOK: false},

		{name: "scripts_allows_exec", pkgPath: mod + "/scripts/ci", impPath: "os/exec", wantOK: true},
		{name: "scripts_denies_unsafe", pkgPath: mod + "/scripts/ci", impPath: "unsafe", wantOK: false},
		{name: "scripts_denies_external", pkgPath: mod + "/scripts/ci", impPath: "go.yaml.in/yaml/v3", wantOK: false},
		{name: "scripts_denies_core", pkgPath: mod + "/scripts/ci", impPath: mod + "/core/conc", wantOK: false},
	})
}

func TestCheckImportCoreEntropyBoundary(t *testing.T) {
	const mod = vetutil.RootModule
	runImportCases(t, []importCase{
		{name: "ports_prod_denies_crypto_rand", pkgPath: mod + "/core/ports", impPath: "crypto/rand", wantOK: false},
		{name: "ports_prod_denies_math_rand", pkgPath: mod + "/core/ports", impPath: "math/rand", wantOK: false},
		{name: "ports_prod_denies_math_rand_v2", pkgPath: mod + "/core/ports", impPath: "math/rand/v2", wantOK: false},
		{name: "scheduler_prod_denies_crypto_rand", pkgPath: mod + "/core/internal/scheduler", impPath: "crypto/rand", wantOK: false},
		{name: "rangesteal_prod_denies_math_rand_v2", pkgPath: mod + "/core/internal/rangesteal", impPath: "math/rand/v2", wantOK: false},
		{name: "engine_prod_denies_crypto_rand", pkgPath: mod + "/core/engine", impPath: "crypto/rand", wantOK: false},
		{name: "engine_prod_denies_math_rand_v2", pkgPath: mod + "/core/engine", impPath: "math/rand/v2", wantOK: false},
		{name: "ports_test_allows_crypto_rand", pkgPath: mod + "/core/ports", isTest: true, impPath: "crypto/rand", wantOK: true},
		{name: "scheduler_test_allows_math_rand_v2", pkgPath: mod + "/core/internal/scheduler", isTest: true, impPath: "math/rand/v2", wantOK: true},
		{name: "engine_test_allows_crypto_rand", pkgPath: mod + "/core/engine", isTest: true, impPath: "crypto/rand", wantOK: true},
		{name: "osfs_prod_allows_crypto_rand", pkgPath: mod + "/core/osfs", impPath: "crypto/rand", wantOK: true},
		{name: "sim_prod_allows_math_rand_v2", pkgPath: mod + "/core/internal/sim", impPath: "math/rand/v2", wantOK: true},
	})
}
