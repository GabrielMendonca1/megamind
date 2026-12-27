package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// git runs git at the root of the repository.
func git(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", ".."}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return string(out)
}

// A checkout on Windows may write CRLF, and no shell runs a script like that:
// every script must be marked eol=lf, whatever its name.
func TestShellScriptsKeepLF(t *testing.T) {
	scripts := []string{}
	for _, name := range strings.Split(strings.Trim(git(t, "", "ls-files", "-z"), "\x00"), "\x00") {
		if strings.HasSuffix(name, ".sh") || shebang(filepath.Join("..", name)) {
			scripts = append(scripts, name)
		}
	}
	if len(scripts) < 20 {
		t.Fatalf("only %d scripts found", len(scripts))
	}
	fields := strings.Split(git(t, strings.Join(scripts, "\x00"), "check-attr", "-z", "--stdin", "eol"), "\x00")
	for i := 0; i+2 < len(fields); i += 3 {
		if fields[i+2] != "lf" {
			t.Errorf("%s: eol is %s, want lf (.gitattributes)", fields[i], fields[i+2])
		}
	}
}

// The files that hold the secrets of an installation, where the guides put
// them, must be ones git does not take. A new one is found by its use: what
// compose reads, and what stands beside an example of it.
func TestSecretsOfAnInstallationStayOut(t *testing.T) {
	want := map[string]bool{}
	for _, name := range strings.Fields(git(t, "", "ls-files")) {
		if real, ok := strings.CutSuffix(name, ".example"); ok {
			want[real] = true
		}
		if base := filepath.Base(name); base == "compose.yaml" || base == "docker-compose.yml" {
			raw, err := os.ReadFile(filepath.Join("..", name))
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range regexp.MustCompile(`(?m)^\s*(?:env_file|file):\s*["']?(?:\./)?([\w./-]+)|^\s*-\s*["']?\./([\w./-]*(?:secret|\.env)[\w./-]*):`).FindAllStringSubmatch(string(raw), -1) {
				want[filepath.Join(filepath.Dir(name), m[1]+m[2])] = true
			}
		}
	}
	if len(want) == 0 {
		t.Fatal("no such file found")
	}
	for name := range want {
		if err := exec.Command("git", "-C", "..", "-c", "core.excludesFile=", "check-ignore", "-q", "--no-index", name).Run(); err != nil {
			t.Errorf("%s would be committed: add it to .gitignore", name)
		}
	}
	for _, name := range strings.Fields(git(t, "", "ls-files", "-ci", "--exclude-standard")) {
		t.Errorf("%s is ignored, and in the repository", name)
	}
}

var (
	pipedCurl = regexp.MustCompile("curl [^|<`\\n]*install\\.sh[^|<`\\n]*\\| *(?:ba)?sh\\b")
	pipedIrm  = regexp.MustCompile("(?i)(?:irm|iwr|invoke-restmethod) [^|<`\\n]*install\\.ps1[^|<`\\n]*\\| *iex\\b")
)

// The command we ask people to paste runs what a server sent. curl -f passes
// the text of a redirect on as if it were the installer, and PowerShell
// follows one anywhere: each must refuse it, unless the address is one of
// GitHub's, which answers with a redirect to its files.
func TestInstallCommandsRefuseRedirects(t *testing.T) {
	found := 0
	for _, name := range strings.Fields(git(t, "", "ls-files", "*.md", "*.html", "*.go", "*.tmpl")) {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("..", name))
		if err != nil {
			continue // deleted, not committed yet
		}
		for _, command := range pipedCurl.FindAllString(string(raw), -1) {
			found++
			if !strings.Contains(command, "https://github.com/") && !(strings.Contains(command, "--max-redirs 0 ") && regexp.MustCompile(` -\w*f\w*L|-\w*L\w*f`).MatchString(command)) {
				t.Errorf("%s: %q runs the text of a redirect: curl -fsSL --max-redirs 0", name, command)
			}
		}
		for _, command := range pipedIrm.FindAllString(string(raw), -1) {
			found++
			if !strings.Contains(command, "https://github.com/") && !strings.Contains(command, "-MaximumRedirection 0 ") {
				t.Errorf("%s: %q follows a redirect: irm -MaximumRedirection 0", name, command)
			}
		}
	}
	if found < 5 {
		t.Fatalf("only %d commands found", found)
	}
}

// Windows PowerShell 5.1 gives no exit code for a process it started, unless
// its handle was read while it ran: a good install then counts as failed.
func TestPowerShellReadsTheHandleBeforeTheExitCode(t *testing.T) {
	started := regexp.MustCompile(`(?i)\$(\w+)\s*=\s*Start-Process\b[^\n]*-PassThru`)
	found := 0
	for _, name := range strings.Fields(git(t, "", "ls-files", "*.ps1")) {
		raw, err := os.ReadFile(filepath.Join("..", name))
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		for _, m := range started.FindAllStringSubmatchIndex(text, -1) {
			process, rest := text[m[2]:m[3]], text[m[1]:]
			exit := strings.Index(rest, "$"+process+".ExitCode")
			if exit < 0 || strings.Contains(strings.SplitN(rest, "\n", 2)[0]+text[m[0]:m[1]], "-Wait") {
				continue // with -Wait it reads the handle itself
			}
			found++
			if handle := strings.Index(rest, "$"+process+".Handle"); handle < 0 || handle > exit {
				t.Errorf("%s: $%s.ExitCode is empty in PowerShell 5.1: read $%s.Handle right after Start-Process", name, process, process)
			}
		}
	}
	if found == 0 {
		t.Fatal("no process found")
	}
}

// The pages of the server and of the website, and where each one's files are.
var assets = map[string]string{"server/": "server/internal/account/web/assets/", "website/": "website/web/assets/"}

var assetRef = regexp.MustCompile(`/assets/([\w.-]+\.(?:css|js|svg))(\?v=(\w*))?`)

// A browser keeps a stylesheet it has seen, so a page that needs the new one
// must ask for another address. The address carries the hash of the file: a
// change of the file alone fails here.
func TestPagesNameTheAssetsTheyNeed(t *testing.T) {
	found := 0
	for _, name := range strings.Fields(git(t, "", "ls-files", "*.html")) {
		for module, folder := range assets {
			if !strings.HasPrefix(name, module) {
				continue
			}
			page, err := os.ReadFile(filepath.Join("..", name))
			if err != nil {
				t.Fatal(err)
			}
			for _, ref := range assetRef.FindAllStringSubmatch(string(page), -1) {
				if ref[2] == "" && !strings.HasSuffix(ref[1], ".css") {
					continue // a picture that never changes under its name
				}
				raw, err := os.ReadFile(filepath.Join("..", folder, ref[1]))
				if err != nil {
					t.Errorf("%s: %v", name, err)
					continue
				}
				if want := fmt.Sprintf("%x", sha256.Sum256(raw))[:8]; ref[3] != want {
					t.Errorf("%s asks for %s?v=%s, and the file is now ?v=%s", name, ref[1], ref[3], want)
				}
				found++
			}
		}
	}
	if found < 5 {
		t.Fatalf("only %d references found", found)
	}
}

var (
	workFolder = regexp.MustCompile(`(?m)^\s*(?:working-directory:\s*|(?:- )?(?:run:\s*)?cd )([\w./-]+)`)
	workScript = regexp.MustCompile(`(?m)(?:run:\s*|\s|^)(?:bash |sh |python3 |\./)?((?:[\w-]+/)+[\w.-]+\.(?:sh|py|ps1))\b`)
	workFilter = regexp.MustCompile(`-run '?\^?\(?([\w|]+)\)?\$?'?`)
	workModule = regexp.MustCompile(`module: ([\w-]+)`)
)

// A workflow that names a folder, a script or a test that is gone fails only
// when it runs, and one that filters tests by name leaves the others out: each
// module must also run all of its tests on every pull request.
func TestWorkflowsNameWhatExists(t *testing.T) {
	inTests := git(t, "", "grep", "-hoE", "^func Test[A-Za-z0-9_]+", "--", "*_test.go")
	for _, name := range strings.Fields(git(t, "", "ls-files", ".github/workflows")) {
		raw, err := os.ReadFile(filepath.Join("..", name))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range append(workFolder.FindAllStringSubmatch(string(raw), -1), workScript.FindAllStringSubmatch(string(raw), -1)...) {
			if _, err := os.Stat(filepath.Join("..", m[1])); err != nil {
				t.Errorf("%s: %s does not exist", name, m[1])
			}
		}
		for _, m := range workFilter.FindAllStringSubmatch(string(raw), -1) {
			for _, test := range strings.Split(m[1], "|") {
				if !strings.Contains(inTests, "func "+test) {
					t.Errorf("%s runs only %s, which does not exist", name, test)
				}
			}
		}
	}
	raw, err := os.ReadFile("../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	ci := string(raw)
	if strings.Contains(ci, "-run ") && workFilter.MatchString(regexp.MustCompile(`(?m)^.*prtests.*$`).ReplaceAllString(ci, "")) {
		t.Error("ci.yml filters tests by name: the others would not run")
	}
	if regexp.MustCompile(`(?m)^    paths(-ignore)?:`).MatchString(ci) {
		t.Error("ci.yml runs only for some paths")
	}
	whole := map[string]bool{}
	for _, m := range workModule.FindAllStringSubmatch(ci, -1) {
		whole[m[1]] = strings.Contains(ci, "go test ${{ matrix.race }} -timeout 20m ./...")
	}
	whole["server"] = regexp.MustCompile(`working-directory: server\n(?s:.{0,400}?)go test [^\n]*\./\.\.\.`).MatchString(ci)
	whole["lint"] = strings.Contains(ci, "bash lint/run.sh")
	for _, mod := range strings.Fields(git(t, "", "ls-files", "*go.mod")) {
		if module := filepath.Dir(mod); !strings.Contains(module, "testdata") && !whole[module] {
			t.Errorf("ci.yml does not run all the tests of %s", module)
		}
	}
}

func shebang(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false // removed, or a link to a folder
	}
	defer f.Close()
	head := make([]byte, 64)
	n, _ := f.Read(head)
	return bytes.HasPrefix(head[:n], []byte("#!")) && bytes.Contains(head[:n], []byte("sh"))
}

var (
	setting = regexp.MustCompile("`([A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+)(?:=[^`]*)?`")
	elided  = regexp.MustCompile("`…_[A-Z0-9_]+`")
)

// A setting in a guide is one that something reads, under its whole name. One
// that is described in pieces ("each also as …_FILE") was not the real one.
func TestGuidesNameRealSettings(t *testing.T) {
	words := map[string]bool{}
	for _, word := range strings.Fields(git(t, "", "grep", "-hoIE", `[A-Z][A-Z0-9]*(_[A-Z0-9]+)+`, "--", ".", ":!*.md")) {
		words[word] = true
	}
	found := 0
	for _, name := range strings.Fields(git(t, "", "ls-files", "README.md", "*/README.md", "deploy/*.md", "docs/MACHINES.md", "docs/SELF-HOST.md")) {
		raw, err := os.ReadFile(filepath.Join("..", name))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range setting.FindAllStringSubmatch(string(raw), -1) {
			found++
			if strings.HasPrefix(m[1], "ACME_") { // the company of the examples
				continue
			}
			// NAME_FILE may hold what NAME_JSON does.
			if base, isFile := strings.CutSuffix(m[1], "_FILE"); !words[m[1]] && !(isFile && words[base+"_JSON"]) {
				t.Errorf("%s: nothing reads %s", name, m[1])
			}
		}
		for _, m := range elided.FindAllString(string(raw), -1) {
			t.Errorf("%s: write the whole name instead of %s", name, m)
		}
	}
	if found < 30 {
		t.Fatalf("only %d settings found", found)
	}
}

var randomText = regexp.MustCompile(`(?m)const (\w+) = randomBytes\(\d+\)\.toString\("base64(?:url)?"\)`)

// Random text that is an argument of a command may begin with a dash, one time
// in 64, and the command takes it for an option: hex has none.
func TestRandomArgumentsAreHex(t *testing.T) {
	for _, name := range strings.Fields(git(t, "", "ls-files", "*.ts", "*.mjs", "*.js")) {
		raw, err := os.ReadFile(filepath.Join("..", name))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range randomText.FindAllStringSubmatch(string(raw), -1) {
			argument := regexp.MustCompile(`(?:spawn|spawnSync|execFile|execFileSync|run)\(\s*(?:[\w."']+,\s*)?\[[^\]]*\b` + m[1] + `\b`)
			if argument.Match(raw) {
				t.Errorf("%s: %s may begin with a dash: use hex", name, m[1])
			}
		}
	}
}
