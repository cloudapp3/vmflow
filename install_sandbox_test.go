//go:build linux || darwin

package vmflow

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// The installer tests never run install.sh against the real system. The
// shipped script has no test hooks on purpose, because it is a `curl | bash`
// script, so the harness runs a relocated copy instead: every system location
// the script can reach is moved into a per-test sandbox, and the script can
// only see a vmflow binary that the test staged itself.
//
// Without the sandbox, the automatic-install tests reused whatever vmflow they
// found in the real /usr/local/bin and overwrote it with the test stub
// whenever the suite ran on a machine with vmflow installed.

// installerSystemPaths lists every absolute system location install.sh can
// read or write. Each one is replaced by the same path under the sandbox root
// before the script runs. A new location in install.sh fails
// relocateInstallerSystemPaths until it is added here.
var installerSystemPaths = []string{
	"/Library/Application Support/vmflow",
	"/Library/LaunchDaemons",
	"/etc/systemd/system",
	"/etc/vmflow",
	"/usr/local/bin",
	"/var/log/vmflow",
}

// installerCommandPaths are the absolute paths the relocated script keeps:
// system commands it executes and device files it opens. None of them can
// hold a vmflow installation.
var installerCommandPaths = []string{
	"/bin/install",
	"/bin/mkdir",
	"/bin/sudo",
	"/bin/test",
	"/dev/null",
	"/dev/tty",
	"/usr/bin/env",
	"/usr/bin/install",
	"/usr/bin/mkdir",
	"/usr/bin/sudo",
	"/usr/bin/test",
}

var (
	// installerSystemPathPattern finds absolute paths under system roots.
	installerSystemPathPattern = regexp.MustCompile(`/(?:Applications|Library|System|bin|dev|etc|home|opt|private|root|sbin|srv|usr|var)(?:/[A-Za-z0-9._+-]+)*`)
	// installerSandboxRootPattern accepts only roots that are safe to splice
	// into shell source without quoting.
	installerSandboxRootPattern = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)
)

// relocateInstallerSystemPaths returns script with every system location moved
// under root, or an error when the script still reaches a system path that is
// neither relocated nor one of the allowed commands and devices.
func relocateInstallerSystemPaths(script, root string) (string, error) {
	if !installerSandboxRootPattern.MatchString(root) {
		return "", fmt.Errorf("sandbox root %q is not a plain absolute path", root)
	}
	relocated := script
	for _, literal := range installerSystemPaths {
		relocated = replacePathLiteral(relocated, literal, root+literal, false)
	}
	// /usr/bin and /bin are both command sources (/usr/bin/sudo) and, named
	// alone, directories the uninstaller searches. Only the bare form moves.
	for _, directory := range []string{"/usr/bin", "/bin"} {
		relocated = replacePathLiteral(relocated, directory, root+directory, true)
	}
	if left := unrelocatedSystemPaths(relocated, root); len(left) > 0 {
		return "", fmt.Errorf("system paths are not sandboxed: %s", strings.Join(left, ", "))
	}
	return relocated, nil
}

// replacePathLiteral replaces literal with replacement wherever literal starts
// an absolute path. With bareOnly set, a literal that continues into a longer
// path (such as /usr/bin inside /usr/bin/sudo) is left alone.
func replacePathLiteral(text, literal, replacement string, bareOnly bool) string {
	var result strings.Builder
	index := 0
	for index < len(text) {
		next := strings.Index(text[index:], literal)
		if next < 0 {
			break
		}
		next += index
		end := next + len(literal)
		result.WriteString(text[index:next])
		continues := bareOnly && end < len(text) && isPathNameByte(text[end])
		if isPathStart(text, next) && !continues {
			result.WriteString(replacement)
		} else {
			result.WriteString(literal)
		}
		index = end
	}
	result.WriteString(text[index:])
	return result.String()
}

// unrelocatedSystemPaths lists the system paths that script still mentions
// outside root, beyond the commands and devices it is allowed to use.
func unrelocatedSystemPaths(script, root string) []string {
	seen := map[string]bool{}
	var found []string
	for _, location := range installerSystemPathPattern.FindAllStringIndex(script, -1) {
		path := script[location[0]:location[1]]
		if !isPathStart(script, location[0]) ||
			strings.HasPrefix(path, root+"/") || slices.Contains(installerCommandPaths, path) {
			continue
		}
		if !seen[path] {
			seen[path] = true
			found = append(found, path)
		}
	}
	sort.Strings(found)
	return found
}

// isPathStart reports whether index begins an absolute path instead of
// continuing a word, a variable expansion, or a longer path such as the
// "/Library" inside "$HOME/Library/Application Support".
func isPathStart(text string, index int) bool {
	if index == 0 {
		return true
	}
	previous := text[index-1]
	switch {
	case previous >= 'a' && previous <= 'z', previous >= 'A' && previous <= 'Z', previous >= '0' && previous <= '9':
		return false
	case strings.IndexByte("_.$}{/", previous) >= 0:
		return false
	}
	return true
}

func isPathNameByte(value byte) bool {
	return strings.IndexByte("/._+-", value) >= 0 ||
		value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9'
}

// installerSandbox is the private stand-in for the system root of one test.
type installerSandbox struct {
	root   string
	script string
}

func newInstallerSandbox(t *testing.T) installerSandbox {
	t.Helper()
	root, err := os.MkdirTemp("", "vmflow-install-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	source, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	relocated, err := relocateInstallerSystemPaths(string(source), root)
	if err != nil {
		t.Fatalf("install.sh cannot be sandboxed: %v", err)
	}
	script := filepath.Join(root, "install.sh")
	if err := os.WriteFile(script, []byte(relocated), 0o700); err != nil {
		t.Fatal(err)
	}
	return installerSandbox{root: root, script: script}
}

// installerTestEnv builds the environment of one installer run. The script can
// only see a vmflow binary the test staged under the test temporary directory,
// and HOME plus the XDG directories default into the sandbox unless the test
// already pointed them at a temporary directory.
func installerTestEnv(fixture installFixture) []string {
	home := filepath.Join(fixture.systemRoot, "home")
	env := append(os.Environ(),
		"PATH="+fixture.fakeBin+string(os.PathListSeparator)+installerTestPath(os.Getenv("PATH")),
		"FAKE_ARCHIVE="+fixture.archive,
		"FAKE_CHECKSUMS="+fixture.checksums,
		"FAKE_VERSION=v"+testInstallVersion,
	)
	defaults := [][2]string{
		{"HOME", home},
		{"XDG_CACHE_HOME", filepath.Join(home, ".cache")},
		{"XDG_CONFIG_HOME", filepath.Join(home, ".config")},
	}
	for _, pair := range defaults {
		if !isInsideDirectory(os.TempDir(), os.Getenv(pair[0])) {
			env = append(env, pair[0]+"="+pair[1])
		}
	}
	return env
}

// installerTestPath removes inherited PATH entries that would let the
// installer resolve a vmflow the test did not stage: a real installation on
// the developer's PATH would otherwise be upgraded or uninstalled by a test.
func installerTestPath(inherited string) string {
	return dropPathEntries(inherited, func(entry string) bool {
		return hidesUnstagedVmflow(entry, os.TempDir())
	})
}

func dropPathEntries(path string, drop func(entry string) bool) string {
	kept := make([]string, 0, 8)
	for _, entry := range filepath.SplitList(path) {
		if drop(entry) {
			continue
		}
		kept = append(kept, entry)
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

// hidesUnstagedVmflow reports whether a PATH entry outside testTempDir holds
// an executable vmflow binary.
func hidesUnstagedVmflow(entry, testTempDir string) bool {
	return !isInsideDirectory(testTempDir, entry) && hasExecutableVmflow(entry)
}

func hasExecutableVmflow(directory string) bool {
	info, err := os.Stat(filepath.Join(directory, "vmflow"))
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

// isInsideDirectory reports whether path is directory itself or lies below it.
func isInsideDirectory(directory, path string) bool {
	relative, err := filepath.Rel(directory, filepath.Clean(path))
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator))
}

func TestRelocateInstallerSystemPaths(t *testing.T) {
	const root = "/tmp/vmflow-install-123456789"
	const script = `#!/usr/bin/env bash
# comment mentioning /usr/local/bin
INSTALL_DIR="/usr/local/bin"
for candidate in /usr/bin/sudo /bin/sudo; do :; done
for d in /usr/local/bin /usr/bin "$HOME/.local/bin" "$HOME/bin"; do :; done
USER_CONFIG_DIR="$HOME/Library/Application Support/vmflow"
SYSTEM_CONFIG_DIR="/etc/vmflow"
if [ -d /var/log/vmflow ]; then :; fi
exec 3</dev/tty
`
	relocated, err := relocateInstallerSystemPaths(script, root)
	if err != nil {
		t.Fatalf("relocate returned error: %v", err)
	}
	for _, want := range []string{
		"# comment mentioning " + root + "/usr/local/bin\n",
		`INSTALL_DIR="` + root + `/usr/local/bin"` + "\n",
		"for d in " + root + "/usr/local/bin " + root + `/usr/bin "$HOME/.local/bin" "$HOME/bin"; do :; done` + "\n",
		`SYSTEM_CONFIG_DIR="` + root + `/etc/vmflow"` + "\n",
		"if [ -d " + root + "/var/log/vmflow ]; then :; fi\n",
	} {
		if !strings.Contains(relocated, want) {
			t.Fatalf("relocated script lacks %q:\n%s", want, relocated)
		}
	}
	for _, kept := range []string{
		"#!/usr/bin/env bash\n",
		"for candidate in /usr/bin/sudo /bin/sudo; do :; done\n",
		`USER_CONFIG_DIR="$HOME/Library/Application Support/vmflow"` + "\n",
		"exec 3</dev/tty\n",
	} {
		if !strings.Contains(relocated, kept) {
			t.Fatalf("relocated script changed %q:\n%s", kept, relocated)
		}
	}
	if strings.Contains(relocated, `INSTALL_DIR="/usr/local/bin"`) || strings.Contains(relocated, " /usr/bin \"$HOME") {
		t.Fatalf("a system location was left in place:\n%s", relocated)
	}
}

func TestRelocateInstallerSystemPathsRejectsGapsAndUnsafeRoots(t *testing.T) {
	if _, err := relocateInstallerSystemPaths("cp x /etc/profile.d/vmflow.sh\n", "/tmp/vmflow-install-1"); err == nil || !strings.Contains(err.Error(), "/etc/profile.d/vmflow.sh") {
		t.Fatalf("unknown system path error = %v, want it to name /etc/profile.d/vmflow.sh", err)
	}
	if _, err := relocateInstallerSystemPaths("echo ok\n", "/tmp/sandbox with spaces"); err == nil {
		t.Fatal("a sandbox root that needs shell quoting was accepted")
	}
}

func TestInstallerSandboxCoversInstallScript(t *testing.T) {
	source, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	const root = "/tmp/vmflow-install-123456789"
	relocated, err := relocateInstallerSystemPaths(string(source), root)
	if err != nil {
		t.Fatalf("install.sh cannot be sandboxed: %v", err)
	}
	for _, literal := range installerSystemPaths {
		if replacePathLiteral(relocated, literal, "", false) != relocated {
			t.Fatalf("install.sh still reaches %s after relocation", literal)
		}
	}
	for _, command := range installerCommandPaths {
		if !strings.Contains(string(source), command) {
			t.Fatalf("installerCommandPaths lists %s, which install.sh no longer uses", command)
		}
	}
}

func TestDropPathEntriesKeepsOrderAndOtherEntries(t *testing.T) {
	kept := dropPathEntries("/one::/two:/three:", func(entry string) bool { return entry == "/two" })
	if want := "/one::/three:"; kept != want {
		t.Fatalf("dropPathEntries = %q, want %q", kept, want)
	}
}

func TestHidesUnstagedVmflowOnlyOutsideTheTestTempDir(t *testing.T) {
	base := t.TempDir()
	for _, name := range []string{"staged", "plain"} {
		if err := os.Mkdir(filepath.Join(base, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeExecutable(t, filepath.Join(base, "staged", "vmflow"), "staged\n")
	outside, err := os.MkdirTemp("", "vmflow-outside-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(outside) })
	if err := os.Mkdir(filepath.Join(outside, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, filepath.Join(outside, "real", "vmflow"), "real\n")

	for entry, want := range map[string]bool{
		filepath.Join(base, "staged"):     false, // staged by the test
		filepath.Join(base, "plain"):      false, // nothing to find
		filepath.Join(outside, "real"):    true,
		filepath.Join(outside, "missing"): false,
	} {
		if got := hidesUnstagedVmflow(entry, base); got != want {
			t.Fatalf("hidesUnstagedVmflow(%q) = %v, want %v", entry, got, want)
		}
	}
}

func TestInstallScriptRootDefaultsToSystemBin(t *testing.T) {
	fixture := newInstallFixture(t, "config.yaml")
	installFakeUID(t, fixture.fakeBin, "0")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", "/usr/bin:/bin")

	out := runInstallScriptArgs(t, fixture, true, "--version", "v"+testInstallVersion)
	systemBin := filepath.Join(fixture.systemRoot, "usr", "local", "bin")
	assertFileContent(t, filepath.Join(systemBin, "vmflow"), "test-binary\n")
	if !strings.Contains(out, "Installed vmflow v"+testInstallVersion+" to "+filepath.Join(systemBin, "vmflow")) {
		t.Fatalf("root install did not report the system bin directory:\n%s", out)
	}
}

func TestInstallScriptReusesExistingSystemInstallOutsidePath(t *testing.T) {
	fixture := newInstallFixture(t, "config.yaml")
	home := t.TempDir()
	systemBin := filepath.Join(fixture.systemRoot, "usr", "local", "bin")
	if err := os.MkdirAll(systemBin, 0o755); err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, filepath.Join(systemBin, "vmflow"), "old-binary\n")
	installFakeUID(t, fixture.fakeBin, "1000")
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/zsh")
	t.Setenv("PATH", "/usr/bin:/bin")

	out := runInstallScriptArgs(t, fixture, true, "--version", "v"+testInstallVersion)
	assertFileContent(t, filepath.Join(systemBin, "vmflow"), "test-binary\n")
	if !strings.Contains(out, "Using existing installation directory: "+systemBin) {
		t.Fatalf("installer did not reuse the existing system install:\n%s", out)
	}
	if _, err := os.Lstat(filepath.Join(home, ".local", "bin")); !os.IsNotExist(err) {
		t.Fatalf("upgrading a system install created a second user install: %v", err)
	}
}

func TestInstallScriptFallbackUninstallRemovesRelocatedSystemLocations(t *testing.T) {
	fixture := newInstallFixture(t, "config.yaml")
	home := t.TempDir()
	installDir := filepath.Join(home, "bin")
	if err := os.Mkdir(installDir, 0o700); err != nil {
		t.Fatal(err)
	}
	binaryPath := filepath.Join(installDir, "vmflow")
	writeExecutable(t, binaryPath, "#!/bin/sh\nexit 1\n")

	systemConfig := filepath.Join(fixture.systemRoot, "etc", "vmflow")
	unitDir := filepath.Join(fixture.systemRoot, "etc", "systemd", "system")
	systemLogs := filepath.Join(fixture.systemRoot, "var", "log", "vmflow")
	for _, directory := range []string{systemConfig, unitDir, systemLogs} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	systemConfigFile := filepath.Join(systemConfig, "config.yaml")
	systemMarker := filepath.Join(systemConfig, testConfigMarker)
	unitFile := filepath.Join(unitDir, "vmflow.service")
	systemLogFile := filepath.Join(systemLogs, "vmflow.log")
	for path, content := range map[string]string{
		systemConfigFile: "version: 1\nrules: []\n",
		systemMarker:     "vmflow\n",
		unitFile:         "[Unit]\n",
		systemLogFile:    "log\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	writeExecutable(t, filepath.Join(fixture.fakeBin, "uname"), "#!/bin/sh\nprintf 'Linux\\n'\n")
	writeExecutable(t, filepath.Join(fixture.fakeBin, "systemctl"), `#!/bin/sh
set -eu
if [ "${1:-}" = "is-active" ]; then
  printf 'inactive\n'
  exit 3
fi
exit 0
`)

	out := runInstallScriptArgs(t, fixture, true, "--uninstall", "--dir", installDir)
	if !strings.Contains(out, "vmflow uninstalled") || !strings.Contains(out, "removed "+systemLogs) ||
		!strings.Contains(out, "removed vmflow-managed config files from "+systemConfig) {
		t.Fatalf("fallback uninstall did not clean the system locations:\n%s", out)
	}
	for _, path := range []string{binaryPath, systemConfigFile, systemMarker, unitFile, systemLogFile, systemConfig, systemLogs} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("fallback uninstall left %s behind: %v", path, err)
		}
	}
}
