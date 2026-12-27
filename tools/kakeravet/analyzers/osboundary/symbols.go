package osboundary

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
)

type boundaryPolicy struct {
	allowOSFS     bool
	allowEnv      bool
	allowExec     bool
	checkCoreTime bool
}

func checkBoundarySymbols(pass *analysis.Pass, policy boundaryPolicy) {
	reported := make(map[token.Pos]bool)
	var diags []vetutil.Diag
	vetutil.InspectorOf(pass).Preorder([]ast.Node{(*ast.SelectorExpr)(nil), (*ast.Ident)(nil)}, func(n ast.Node) {
		if vetutil.IsPosInTestFile(pass, n.Pos()) {
			return
		}
		checkBoundaryNode(pass, n, policy, reported, &diags)
	})
	vetutil.ReportSortedDedup(pass, diags, false)
}

func checkBoundaryNode(pass *analysis.Pass, n ast.Node, policy boundaryPolicy, reported map[token.Pos]bool, diags *[]vetutil.Diag) {
	switch node := n.(type) {
	case *ast.SelectorExpr:
		if sel := pass.TypesInfo.Selections[node]; sel != nil {
			if !policy.allowOSFS && vetutil.TypeContainsNamed(sel.Recv(), "os", "Root") {
				appendOnce(node.Sel, reported, diags, "osboundary: calling os.Root methods is forbidden outside core/osfs; route filesystem I/O through core/osfs.ScopedFS")
			}
			return
		}
		if obj := pass.TypesInfo.Uses[node.Sel]; obj != nil {
			checkBannedObject(node.Sel, obj, policy, reported, diags)
		}
	case *ast.Ident:
		if obj := pass.TypesInfo.Uses[node]; obj != nil {
			checkBannedObject(node, obj, policy, reported, diags)
		}
	}
}

func checkBannedObject(node ast.Node, obj types.Object, policy boundaryPolicy, reported map[token.Pos]bool, diags *[]vetutil.Diag) {
	pkgPath, name := vetutil.ObjectPkgPath(obj), obj.Name()
	if pkgPath == "" || isMethodObject(obj) {
		return
	}
	switch {
	case !policy.allowOSFS && isOSFSBannedSymbol(pkgPath, name):
		appendOnce(node, reported, diags,
			"osboundary: direct OS filesystem primitive ("+pkgPath+"."+name+") is forbidden outside core/osfs; use core/osfs.ScopedFS")
	case !policy.allowEnv && isEnvBannedSymbol(pkgPath, name):
		appendOnce(node, reported, diags,
			"osboundary: direct environment variable API ("+pkgPath+"."+name+") is forbidden outside internal/host/sys")
	case !policy.allowExec && isExecBannedSymbol(pkgPath, name):
		appendOnce(node, reported, diags,
			"osboundary: direct process execution API ("+pkgPath+"."+name+") is forbidden outside internal/host/hook and internal/host/sys")
	case policy.checkCoreTime && isCoreTimeBannedSymbol(pkgPath, name):
		appendOnce(node, reported, diags,
			"osboundary: direct wall-clock/timer API ("+pkgPath+"."+name+") is forbidden in core/ outside core/internal/sim; inject ports.Clock")
	}
}

func isMethodObject(obj types.Object) bool {
	fn, ok := obj.(*types.Func)
	if !ok || fn == nil {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	return ok && sig != nil && sig.Recv() != nil
}

func appendOnce(node ast.Node, reported map[token.Pos]bool, diags *[]vetutil.Diag, msg string) {
	pos := node.Pos()
	if !pos.IsValid() || reported[pos] {
		return
	}
	reported[pos] = true
	*diags = append(*diags, vetutil.Diag{Pos: pos, End: node.End(), Msg: msg})
}

func isOSFSBannedSymbol(pkgPath, name string) bool {
	switch pkgPath {
	case "os":
		return slices.Contains([]string{
			"Open", "OpenFile", "Create", "CreateTemp", "OpenInRoot", "ReadFile", "WriteFile", "ReadDir",
			"Mkdir", "MkdirAll", "MkdirTemp", "Remove", "RemoveAll", "Rename", "Link", "Symlink", "Readlink",
			"Stat", "Lstat", "Chmod", "Chown", "Lchown", "Chtimes", "Truncate", "NewFile", "OpenRoot",
			"DirFS", "CopyFS", "Chdir", "Getwd", "Root",
		}, name)
	case "io/ioutil":
		return slices.Contains([]string{"ReadFile", "WriteFile", "ReadDir", "TempFile", "TempDir"}, name)
	case "syscall":
		return slices.Contains([]string{
			"Flock", "FcntlFlock", "Open", "Openat", "Creat", "Unlink", "Unlinkat", "Rmdir", "Rename",
			"Renameat", "Mkdir", "Mkdirat", "Symlink", "Symlinkat", "Link", "Linkat", "Readlink", "Stat",
			"Lstat", "Fstat", "Chmod", "Fchmod", "Chown", "Fchown", "Lchown", "Truncate", "Ftruncate",
		}, name)
	case "golang.org/x/sys/unix":
		return slices.Contains([]string{
			"Flock", "FcntlFlock", "Open", "Openat", "Openat2", "Unlink", "Unlinkat", "Rename", "Renameat",
			"Renameat2", "Mkdir", "Mkdirat", "Symlink", "Symlinkat", "Link", "Linkat", "Readlink", "Readlinkat",
			"Stat", "Lstat", "Fstat", "Fstatat", "Chmod", "Fchmod", "Fchmodat", "Chown", "Fchown", "Fchownat",
			"Lchown", "Fallocate", "Statfs",
		}, name)
	case "golang.org/x/sys/windows":
		return slices.Contains([]string{
			"CreateFile", "LockFileEx", "UnlockFileEx", "MoveFileEx", "DeleteFile", "RemoveDirectory",
			"CreateDirectory", "SetFileInformationByHandle", "GetFileInformationByHandle",
			"GetFileInformationByHandleEx", "GetFinalPathNameByHandle", "GetNamedSecurityInfo",
			"SetNamedSecurityInfo", "GetSecurityInfo", "SetSecurityInfo", "SetEntriesInAcl",
			"SecurityDescriptor", "ACL", "ExplicitAccess", "GetDiskFreeSpaceEx",
		}, name)
	default:
		return false
	}
}

func isEnvBannedSymbol(pkgPath, name string) bool {
	switch pkgPath {
	case "os":
		return slices.Contains([]string{"Getenv", "LookupEnv", "Setenv", "Unsetenv", "Clearenv", "Environ", "ExpandEnv"}, name)
	case "syscall":
		return slices.Contains([]string{"Getenv", "Setenv", "Unsetenv", "Clearenv", "Environ"}, name)
	case "golang.org/x/sys/unix":
		return slices.Contains([]string{"Getenv", "Setenv", "Unsetenv", "Clearenv", "Environ"}, name)
	case "golang.org/x/sys/windows":
		return slices.Contains([]string{
			"GetEnvironmentVariable", "SetEnvironmentVariable",
			"GetEnvironmentStrings", "ExpandEnvironmentStrings",
		}, name)
	default:
		return false
	}
}

func isExecBannedSymbol(pkgPath, name string) bool {
	switch pkgPath {
	case "os":
		return name == "StartProcess"
	case "os/exec":
		return slices.Contains([]string{"Command", "CommandContext", "LookPath", "Cmd"}, name)
	case "syscall":
		return slices.Contains([]string{"ForkExec", "StartProcess", "Exec", "CreateProcess"}, name)
	case "golang.org/x/sys/unix":
		return name == "Exec"
	case "golang.org/x/sys/windows":
		return slices.Contains([]string{"CreateProcess", "CreateProcessAsUser"}, name)
	default:
		return false
	}
}

func isCoreTimeBannedSymbol(pkgPath, name string) bool {
	if pkgPath == "time" {
		return slices.Contains([]string{
			"Now", "Since", "Until", "Sleep", "After", "AfterFunc",
			"NewTimer", "NewTicker", "Tick",
		}, name)
	}
	if pkgPath == "context" {
		return slices.Contains([]string{
			"WithTimeout", "WithTimeoutCause", "WithDeadline", "WithDeadlineCause",
		}, name)
	}
	return false
}
