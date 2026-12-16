//go:build !windows

package applyinator

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode"
)

const (
	installShPath   = "../../install.sh"
	uninstallShPath = "../../system-agent-uninstall.sh"
	sucRunShPath    = "../../package/suc/run.sh"
)

// installShFuncs returns install.sh without do_install, so that eval defines the helper functions only.
func installShFuncs(script string) string {
	body, _, _ := strings.Cut(script, "\ndo_install")
	return body
}

// uninstallShFuncs returns the functions of the uninstall script. It stops before the first call.
func uninstallShFuncs(script string) string {
	_, body, _ := strings.Cut(script, "\nwarn()")
	body, _, _ = strings.Cut(body, "\nsetup_env\n")
	return "warn()" + body
}

// quotingDirNames returns directory names with characters that a shell treats in a special way. An unquoted
// expansion splits a name at whitespace, so a command acts on the wrong paths. A quoted expansion keeps the
// name as one word. The expansion of a variable never runs $(...), backticks, or ; from the value, so these
// tests check path splitting only. TestSucRunShDoesNotParsePathAsShellCode covers code execution.
func quotingDirNames() map[string]string {
	return map[string]string{
		"space":          "with space",
		"tab":            "with\ttab",
		"newline":        "new\nline",
		"carriage":       "cr\rhere",
		"single quote":   "it's",
		"double quote":   `say "hi"`,
		"variable":       "$HOME",
		"substitution":   "$(id)",
		"backtick":       "`id`",
		"semicolon":      "x;id",
		"backslash":      `back\slash`,
		"leading option": "-rf x",
	}
}

// runScriptFunc defines the functions of a script with eval, then runs snippet in dir. The extract
// function returns the part of the script to evaluate.
func runScriptFunc(t *testing.T, scriptPath string, extract func(string) string, dir string, env []string, snippet string) (string, error) {
	t.Helper()
	abs, err := filepath.Abs(scriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Skipf("%s not found: %v", abs, err)
	}
	contents, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	harness := fmt.Sprintf("set -e\neval \"$SCRIPT_FUNCS\"\n%s\n", snippet)
	cmd := exec.Command("sh", "-c", harness)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), env...), "SCRIPT_FUNCS="+extract(string(contents)))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("the script wrote stray entries into the working directory: %v", entries)
	}
}

func TestInstallShEnsureDirectoriesQuotesPaths(t *testing.T) {
	t.Parallel()
	for name, dirName := range quotingDirNames() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			cwd := filepath.Join(root, "cwd")
			varDir := filepath.Join(root, "var", dirName)
			configDir := filepath.Join(root, "config", dirName)
			chownLog := filepath.Join(root, "chown.log")
			mustMkdirAll(t, cwd)

			// chown stays a stub because the test does not run as root. It records each argument.
			snippet := `chown() { printf '%s\0' "$@" >> "$CHOWN_LOG"; }; ensure_directories`
			env := []string{"CATTLE_AGENT_VAR_DIR=" + varDir, "CATTLE_AGENT_CONFIG_DIR=" + configDir, "CHOWN_LOG=" + chownLog}
			out, err := runScriptFunc(t, installShPath, installShFuncs, cwd, env, snippet)
			if err != nil {
				t.Fatalf("ensure_directories failed: %v\n%s", err, out)
			}

			for _, dir := range []string{varDir, filepath.Join(varDir, "interlock"), configDir} {
				info, statErr := os.Stat(dir)
				if statErr != nil {
					t.Errorf("directory %q was not created: %v", dir, statErr)
					continue
				}
				if perm := info.Mode().Perm(); perm != 0o700 {
					t.Errorf("directory %q has mode %o, want 700", dir, perm)
				}
			}
			requireEmptyDir(t, cwd)

			logged, err := os.ReadFile(chownLog)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Split(strings.TrimSuffix(string(logged), "\x00"), "\x00")
			want := []string{"root:root", varDir, "root:root", filepath.Join(varDir, "interlock"), "root:root", configDir}
			if strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("chown arguments = %q, want %q", got, want)
			}
		})
	}
}

func TestInstallShGenerateCattleIdentifierQuotesPaths(t *testing.T) {
	t.Parallel()
	// install.sh builds the identifier with awk. Minimal container images do not ship it.
	if _, err := exec.LookPath("awk"); err != nil {
		t.Skip("awk is not available")
	}
	for name, dirName := range quotingDirNames() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			cwd := filepath.Join(root, "cwd")
			configDir := filepath.Join(root, "config", dirName)
			idFile := filepath.Join(configDir, "cattle-id")
			result := filepath.Join(root, "result")
			mustMkdirAll(t, cwd)
			mustMkdirAll(t, configDir)
			env := []string{"CATTLE_AGENT_CONFIG_DIR=" + configDir, "RESULT=" + result}
			snippet := `generate_cattle_identifier; printf '%s' "$CATTLE_ID" > "$RESULT"`

			// First run generates the identifier. The second run must read the same value back.
			var first string
			for i := 0; i < 2; i++ {
				out, err := runScriptFunc(t, installShPath, installShFuncs, cwd, env, snippet)
				if err != nil {
					t.Fatalf("run %d: generate_cattle_identifier failed: %v\n%s", i+1, err, out)
				}
				stored, err := os.ReadFile(idFile)
				if err != nil {
					t.Fatalf("run %d: the identifier file is missing: %v", i+1, err)
				}
				reported, err := os.ReadFile(result)
				if err != nil {
					t.Fatal(err)
				}
				if strings.TrimSpace(string(stored)) == "" || strings.TrimSpace(string(stored)) != string(reported) {
					t.Fatalf("run %d: stored identifier %q, reported %q", i+1, stored, reported)
				}
				if i == 0 {
					first = string(reported)
				} else if string(reported) != first {
					t.Errorf("the second run generated a new identifier %q, want %q", reported, first)
				}
			}
			requireEmptyDir(t, cwd)
		})
	}
}

func TestUninstallShRemoveFilesQuotesPaths(t *testing.T) {
	t.Parallel()
	for name, dirName := range quotingDirNames() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			cwd := filepath.Join(root, "cwd")
			varDir := filepath.Join(root, "var", dirName)
			configDir := filepath.Join(root, "config", dirName)
			binPrefix := filepath.Join(root, "bin", dirName)
			mustMkdirAll(t, cwd)
			mustMkdirAll(t, filepath.Join(varDir, "work"))
			mustMkdirAll(t, filepath.Join(configDir, "sub"))
			mustMkdirAll(t, filepath.Join(binPrefix, "bin"))
			agentBinary := filepath.Join(binPrefix, "bin", "rancher-system-agent")
			if err := os.WriteFile(agentBinary, nil, 0o700); err != nil {
				t.Fatal(err)
			}

			// An unquoted path splits at whitespace. Each word becomes a separate argument to rm.
			// Create a decoy for every such word, and check that all of them survive.
			var decoys []string
			for _, dir := range []string{varDir, configDir} {
				for _, word := range strings.FieldsFunc(dir, unicode.IsSpace) {
					if word == dir {
						continue
					}
					if !filepath.IsAbs(word) {
						word = filepath.Join(cwd, word)
					}
					if strings.Contains(word, "..") || strings.HasPrefix(word, "-") {
						continue
					}
					if err := os.MkdirAll(word, 0o700); err == nil {
						decoys = append(decoys, word)
					}
				}
			}

			// The script removes two fixed paths under /etc/systemd. The wrapper skips them. It lets every
			// other call reach the real rm.
			snippet := `rm() { case "$*" in */etc/systemd/system/rancher-system-agent*) return 0;; esac; command rm "$@"; }; uninstall_remove_files`
			env := []string{"CATTLE_AGENT_VAR_DIR=" + varDir, "CATTLE_AGENT_CONFIG_DIR=" + configDir, "CATTLE_AGENT_BIN_PREFIX=" + binPrefix}
			out, err := runScriptFunc(t, uninstallShPath, uninstallShFuncs, cwd, env, snippet)
			if err != nil {
				t.Fatalf("uninstall_remove_files failed: %v\n%s", err, out)
			}

			for _, removed := range []string{varDir, configDir, agentBinary} {
				if _, statErr := os.Stat(removed); !os.IsNotExist(statErr) {
					t.Errorf("%q was not removed: %v", removed, statErr)
				}
			}
			for _, decoy := range decoys {
				if _, statErr := os.Stat(decoy); statErr != nil {
					t.Errorf("the script removed %q, which is not one of its paths: %v", decoy, statErr)
				}
			}
		})
	}
}

var (
	heredocStart = regexp.MustCompile(`<<-?\s*\\?['"]?(\w+)['"]?`)
	assignment   = regexp.MustCompile(`^\s*\w+=`)
	agentDirVars = regexp.MustCompile(`\$\{(?:CATTLE_AGENT_(?:VAR_DIR|CONFIG_DIR|BIN_PREFIX)|CACERT|FILE_SA_ENV)}`)
	sucPathVars  = regexp.MustCompile(`\$\{?(?:TMPDIR|TMPDIRBASE|NODE_FILE|CATTLE_AGENT_VAR_DIR|SYSTEM_UPGRADE_NODE_NAME)\b}?`)
	shCString    = regexp.MustCompile(`-c\s+"[^"]*\$`)
)

// unquotedExpansions returns the lines of a script where re matches outside double quotes. It skips
// comments, here-document bodies, and plain assignments, because the shell does not split those.
func unquotedExpansions(script string, re *regexp.Regexp) []string {
	var found []string
	heredocEnd := ""
	for i, line := range strings.Split(script, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if heredocEnd != "" {
			if strings.TrimLeft(line, "\t") == heredocEnd {
				heredocEnd = ""
			}
			continue
		}
		if m := heredocStart.FindStringSubmatch(line); m != nil {
			heredocEnd = m[1]
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if assignment.MatchString(line) && !strings.Contains(line, "$(") {
			continue
		}
		for _, loc := range re.FindAllStringIndex(line, -1) {
			prefix := strings.ReplaceAll(line[:loc[0]], `\"`, "")
			if strings.Count(prefix, `"`)%2 == 0 {
				found = append(found, fmt.Sprintf("line %d: %s", i+1, trimmed))
				break
			}
		}
	}
	return found
}

func readScript(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("%s not readable: %v", path, err)
	}
	return string(contents)
}

// TestScriptsQuoteAgentDirectories guards against a new unquoted use of a path variable. An unquoted
// expansion splits the path at whitespace, so rm, chmod, and mkdir act on the wrong paths.
func TestScriptsQuoteAgentDirectories(t *testing.T) {
	t.Parallel()
	for _, path := range []string{installShPath, uninstallShPath} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			t.Parallel()
			for _, line := range unquotedExpansions(readScript(t, path), agentDirVars) {
				t.Errorf("unquoted path in %s, %s", filepath.Base(path), line)
			}
		})
	}
}

func TestSucRunShQuotesPaths(t *testing.T) {
	t.Parallel()
	script := readScript(t, sucRunShPath)
	for _, line := range unquotedExpansions(script, sucPathVars) {
		t.Errorf("unquoted path in run.sh, %s", line)
	}
	// The path must reach chroot as an argument. A path inside the sh -c string runs as shell code.
	for i, line := range strings.Split(script, "\n") {
		if shCString.MatchString(line) {
			t.Errorf("run.sh line %d interpolates a variable into an sh -c string: %s", i+1, strings.TrimSpace(line))
		}
	}
}

// unitLines pins the quoting of the values in the generated systemd unit. systemd splits an unquoted
// value at whitespace, so a space in the value would cut the command or the variable.
var unitLines = map[string]*regexp.Regexp{
	"Environment CATTLE_LOGLEVEL":            regexp.MustCompile(`(?m)^Environment="CATTLE_LOGLEVEL=\$\{CATTLE_AGENT_LOGLEVEL}"\r?$`),
	"Environment CATTLE_AGENT_CONFIG":        regexp.MustCompile(`(?m)^Environment="CATTLE_AGENT_CONFIG=\$\{CATTLE_AGENT_CONFIG_DIR}/config\.yaml"\r?$`),
	"Environment CATTLE_AGENT_STRICT_VERIFY": regexp.MustCompile(`(?m)^Environment="CATTLE_AGENT_STRICT_VERIFY=\$\{CATTLE_AGENT_STRICT_VERIFY}"\r?$`),
	"ExecStart":                              regexp.MustCompile(`(?m)^ExecStart="\$\{CATTLE_AGENT_BIN_PREFIX}/bin/rancher-system-agent" sentinel\r?$`),
}

func TestInstallShServiceUnitQuotesPaths(t *testing.T) {
	t.Parallel()
	script := readScript(t, installShPath)
	for name, re := range unitLines {
		if !re.MatchString(script) {
			t.Errorf("the generated systemd unit does not quote the path in its %s line", name)
		}
	}
}

// TestSucRunShDoesNotParsePathAsShellCode runs the mktemp line of run.sh. This is the one place where a path
// reaches a shell parser: the line hands it to a nested sh -c. The stub chroot runs the command without a
// chroot, so the test needs no root. A name that contains touch writes to canary if the shell runs it as code.
func TestSucRunShDoesNotParsePathAsShellCode(t *testing.T) {
	t.Parallel()
	var line string
	for _, l := range strings.Split(readScript(t, sucRunShPath), "\n") {
		if strings.HasPrefix(l, "TMPDIR=$(chroot /host") {
			line = strings.TrimSuffix(l, "\r")
		}
	}
	if line == "" {
		t.Fatal("run.sh no longer has the TMPDIR=$(chroot /host ...) line")
	}
	stubs := t.TempDir()
	if err := os.WriteFile(filepath.Join(stubs, "chroot"), []byte("#!/bin/sh\nshift\nexec \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(t.TempDir(), "canary")

	names := map[string]string{
		"space":        "with space",
		"newline":      "x\ntouch " + canary,
		"semicolon":    "x;touch " + canary,
		"substitution": "$(touch " + canary + ")",
		"backtick":     "`touch " + canary + "`",
		"quotes":       `it's "quoted"`,
	}
	for name, dirName := range names {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := filepath.Join(t.TempDir(), dirName)
			mustMkdirAll(t, base)

			cmd := exec.Command("sh", "-c", `PATH="$STUBS:$PATH"; `+line+`; printf %s "$TMPDIR"`)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "STUBS="+stubs, "TMPDIRBASE="+base)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("the line failed: %v\n%s", err, out)
			}
			if !strings.HasPrefix(string(out), base+string(filepath.Separator)) {
				t.Errorf("mktemp did not create a directory inside %q, output: %q", base, out)
			}
			if info, statErr := os.Stat(string(out)); statErr != nil || !info.IsDir() {
				t.Errorf("the temporary directory %q does not exist: %v", out, statErr)
			}
			if _, statErr := os.Stat(canary); !os.IsNotExist(statErr) {
				t.Errorf("the path ran as shell code: stat %s err = %v", canary, statErr)
			}
		})
	}
}
