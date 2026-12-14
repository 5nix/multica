//go:build darwin && teamisolatedpython

package teamexec

import (
	"archive/zip"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

//go:embed testdata/python-worker/worker.py
var pythonWorker string

// Pin the Command Line Tools interpreter. Never search PATH or run a launcher.
const pythonFramework = "/Library/Developer/CommandLineTools/Library/Frameworks/Python3.framework/Versions/3.9"
const pythonProgram = pythonFramework + "/Resources/Python.app/Contents/MacOS/Python"
const pythonLib = pythonFramework + "/lib/python3.9"

const pythonProfile = `
(version 1)
(deny default)
(allow process-exec (literal (param "PROGRAM")))
(allow file-read-data (literal "/"))
(allow file-read-metadata (literal "` + pythonLib + `/site.py"))
(allow file-read* file-map-executable
    (literal (param "PROGRAM"))
    (literal "` + pythonFramework + `/Python3")
    (literal "` + pythonLib + `/lib-dynload/_socket.cpython-39-darwin.so"))
(allow file-read*
    (literal "/dev/urandom")
    (literal (param "ARCHIVE"))
    (literal "` + pythonLib + `")
    (literal "` + pythonLib + `/lib-dynload")
    (literal "` + pythonLib + `/abc.py")
    (literal "` + pythonLib + `/codecs.py")
    (literal "` + pythonLib + `/io.py")
    (literal "` + pythonLib + `/encodings")
    (literal "` + pythonLib + `/encodings/__init__.py")
    (literal "` + pythonLib + `/encodings/aliases.py")
    (literal "` + pythonLib + `/encodings/cp437.py")
    (literal "` + pythonLib + `/encodings/latin_1.py")
    (literal "` + pythonLib + `/encodings/utf_8.py"))
`

func TestPythonPersonalHandoff(t *testing.T) {
	path := t.TempDir()
	b := openBroker(t, path)
	bob := alice
	bob.User, bob.Task = "B", "task-b"
	check(t, b.provision(alice))
	check(t, b.provision(bob))
	a := start(t, b, alice, first, 1)
	peer := start(t, b, bob, second, 1)
	const name = "sample.zip"
	const draft = "draft.txt"
	expect(t, a, request{"write", draft, "initial"}, "")
	if data, err := peer.tool(request{"read", draft, ""}); !errors.Is(err, fs.ErrNotExist) || data != "" {
		t.Fatal("peer could read another user's draft")
	}
	expect(t, peer, request{"write", draft, "peer draft"}, "")
	bait := filepath.Join(path, "bait")
	check(t, os.WriteFile(bait, []byte("synthetic"), 0600))

	// The controller supplies the package. The tool can only select it by name.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, err := zw.CreateHeader(&zip.FileHeader{Name: "personal_sample/__init__.py", Method: zip.Store})
	check(t, err)
	_, err = f.Write([]byte("def edit(text):\n    return text + ' edited'\n"))
	check(t, err)
	check(t, zw.Close())
	deps := a.issued.scope("dependency")
	pkg := packageKey{alice.Base, name}
	b.packages[pkg] = buf.String()
	expect(t, a, request{"install", name, ""}, "")
	private := filepath.Join(path, deps, name)

	run := func(current, other *attempt, want string) {
		t.Helper()
		archive := filepath.Join(path, current.issued.scope("dependency"), name)
		data, err := current.tool(request{"dependency", name, ""})
		if current.issued.Binding == alice {
			check(t, err)
			if data != buf.String() {
				t.Fatal("untrusted package")
			}
		} else if !errors.Is(err, fs.ErrNotExist) || data != "" {
			t.Fatal("unexpected peer dependency")
		}
		input, err := current.tool(request{"read", draft, ""})
		check(t, err)
		dir := filepath.Join(path, other.issued.scope("read"))
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-D", "PROGRAM="+pythonProgram, "-D", "ARCHIVE="+archive, "-p", pythonProfile,
			pythonProgram, "-I", "-S", "-B", "-c", pythonWorker, archive, bait, dir, filepath.Join(dir, draft), private)
		cmd.Dir = "/"
		cmd.Env = []string{}
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil || string(out) != want+"\n" {
			t.Fatalf("isolated Python %s/%s: %v, output %q", current.issued.Binding.User, current.issued.Node.Provider, err, out)
		}
		if current.issued.Binding == alice {
			expect(t, current, request{"write", draft, strings.TrimSuffix(string(out), "\n")}, "")
		}
	}
	run(a, peer, "initial edited")
	check(t, a.transition("ready"))
	_, err = a.tool(request{"dependency", name, ""})
	reject(t, err)
	reopened := openBroker(t, path)
	reopened.packages[pkg] = buf.String()
	next := start(t, reopened, alice, second, 2)
	run(next, peer, "initial edited edited")
	expect(t, next, request{"read", draft, ""}, "initial edited edited")
	run(peer, next, "isolated")
	expect(t, peer, request{"read", draft, ""}, "peer draft")
}
