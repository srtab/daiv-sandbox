package agent

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	EngineCADir = "/usr/local/share/daiv-ca"
	// A mount below the container's /dev tmpfs leaves no mount point behind in an image layer.
	ContainerCADir = "/dev/daiv-ca"

	CABundleFile  = "ca.pem"
	CACertFile    = "egress.pem"
	JavaStoreFile = "ca.p12"
	AptConfFile   = "apt.conf"
	WgetConfFile  = "wgetrc"

	runcName       = "runc"
	runcDir        = "/run/daiv-runc"
	maxSystemCerts = 8 << 20
)

// systemCertFiles are the bundles of Debian and Alpine, Red Hat, SUSE, and Alpine without ca-certificates.
var systemCertFiles = []string{
	"etc/ssl/certs/ca-certificates.crt",
	"etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
	"var/lib/ca-certificates/ca-bundle.pem",
	"etc/ssl/cert.pem",
}

var containerCAEnv = map[string]string{
	"SSL_CERT_FILE":       CABundleFile,
	"CURL_CA_BUNDLE":      CABundleFile,
	"REQUESTS_CA_BUNDLE":  CABundleFile,
	"PIP_CERT":            CABundleFile,
	"GIT_SSL_CAINFO":      CABundleFile,
	"CARGO_HTTP_CAINFO":   CABundleFile,
	"AWS_CA_BUNDLE":       CABundleFile,
	"NODE_EXTRA_CA_CERTS": CACertFile,
	"DENO_CERT":           CACertFile,
	"APT_CONFIG":          AptConfFile,
	"WGETRC":              WgetConfFile,
}

const (
	javaOptions = "JAVA_TOOL_OPTIONS"
	// No trustStoreType: it would also apply to an application's own store, and Java 8's PKCS12 cannot read JKS.
	javaStore = "-Djavax.net.ssl.trustStore=" + ContainerCADir + "/" + JavaStoreFile
)

func IsRunc(argv0 string) bool { return filepath.Base(argv0) == runcName }

func installRunc(caDir, dir string) error {
	if _, err := os.Stat(caDir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	link := filepath.Join(dir, runcName)
	if err := os.Remove(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Symlink(self, link); err != nil {
		return err
	}
	return os.Setenv("PATH", dir+string(filepath.ListSeparator)+os.Getenv("PATH"))
}

// Runc runs the engine's runc with argv, after making the container or build step trust the egress CA. A failure to
// do so is logged and the container starts without it.
func Runc(argv []string) int {
	bin, err := nextRunc()
	if err != nil {
		log.Print(err)
		return 1
	}
	return runRunc(bin, argv, EngineCADir)
}

func runRunc(bin string, argv []string, caDir string) int {
	call := parseRunc(argv[1:])
	var files []certFile
	var err error
	switch call.command {
	case "create", "run":
		files, err = trustContainer(call.bundle, caDir, call.command == "run")
	case "exec":
		err = trustProcess(call.process)
	}
	if err != nil {
		log.Printf("the container may not trust the egress CA: %v", err)
	}
	// BuildKit commits what a run leaves in the root filesystem; created containers keep the CA for their restarts.
	if call.command == "run" && len(files) > 0 {
		return runAndRestore(bin, argv, files)
	}
	err = syscall.Exec(bin, argv, os.Environ())
	log.Printf("%s: %v", bin, err)
	return 1
}

func nextRunc() (string, error) {
	self, err := os.Stat("/proc/self/exe")
	if err != nil {
		return "", err
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		bin := filepath.Join(dir, runcName)
		if st, err := os.Stat(bin); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 && !os.SameFile(st, self) {
			return bin, nil
		}
	}
	return "", errors.New("the engine has no runc")
}

type runcCall struct{ command, bundle, process string }

func parseRunc(args []string) runcCall {
	call := runcCall{bundle: "."}
	for i := 0; i < len(args); i++ {
		name, value, hasValue := strings.Cut(args[i], "=")
		if !strings.HasPrefix(name, "-") {
			if call.command == "" {
				call.command = name
			}
			continue
		}
		var to *string
		switch strings.TrimLeft(name, "-") {
		case "root", "log", "log-format", "rootless", "criu":
			if call.command != "" {
				continue
			}
			to = new(string)
		case "bundle", "b":
			to = &call.bundle
		case "process", "p":
			to = &call.process
		default:
			continue
		}
		if !hasValue {
			if i++; i == len(args) {
				break
			}
			value = args[i]
		}
		*to = value
	}
	return call
}

func runAndRestore(bin string, argv []string, files []certFile) int {
	// Pdeathsig follows the thread that starts the process, not the process.
	runtime.LockOSThread()
	signals := make(chan os.Signal, 64)
	signal.Notify(signals)
	cmd := exec.Command(bin, argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	err := cmd.Start()
	if err == nil {
		go func() {
			for s := range signals {
				if s != syscall.SIGCHLD && s != syscall.SIGURG {
					_ = cmd.Process.Signal(s)
				}
			}
		}()
		err = cmd.Wait()
	}
	for _, f := range files {
		if err := f.restore(); err != nil {
			log.Printf("the egress CA stays in %s: %v", f.name, err)
		}
	}
	if cmd.ProcessState == nil {
		log.Print(err)
		return 1
	}
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return cmd.ProcessState.ExitCode()
}

func trustContainer(dir, caDir string, build bool) ([]certFile, error) {
	path := filepath.Join(dir, "config.json")
	config, err := readObject(path)
	if err != nil {
		return nil, err
	}
	var root struct{ Path string }
	if err := unmarshalField(config, "root", &root); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(root.Path) {
		root.Path = filepath.Join(dir, root.Path)
	}
	ca, err := os.ReadFile(filepath.Join(caDir, CACertFile))
	if err != nil {
		return nil, err
	}
	files, trustErr := trustSystem(root.Path, ca, build)
	return files, errors.Join(trustErr, mountCA(path, caDir, config, files))
}

// mountCA writes config to path with the CA's files mounted and its variables set.
func mountCA(path, caDir string, config map[string]json.RawMessage, files []certFile) error {
	var mounts []json.RawMessage
	if err := unmarshalField(config, "mounts", &mounts); err != nil {
		return err
	}
	mounts = append(mounts, bindMount(caDir, ContainerCADir))
	own, err := bundleWithImageCerts(filepath.Join(caDir, CABundleFile), files)
	if err != nil {
		return err
	}
	if own != nil {
		src, err := filepath.Abs(filepath.Join(filepath.Dir(path), "daiv-ca.pem"))
		if err != nil {
			return err
		}
		if err := os.WriteFile(src, own, 0o644); err != nil {
			return err
		}
		mounts = append(mounts, bindMount(src, ContainerCADir+"/"+CABundleFile))
	}
	var process map[string]json.RawMessage
	if err := unmarshalField(config, "process", &process); err != nil {
		return err
	}
	if err := errors.Join(addCAEnv(process), setField(config, "process", process), setField(config, "mounts", mounts)); err != nil {
		return err
	}
	return writeObject(path, config)
}

func trustProcess(path string) error {
	if path == "" {
		return nil
	}
	process, err := readObject(path)
	if err != nil {
		return err
	}
	if err := addCAEnv(process); err != nil {
		return err
	}
	return writeObject(path, process)
}

func addCAEnv(process map[string]json.RawMessage) error {
	if process == nil {
		return errors.New("the container has no process")
	}
	var env []string
	if err := unmarshalField(process, "env", &env); err != nil {
		return err
	}
	return setField(process, "env", withCAEnv(env))
}

// withCAEnv leaves the image's and the user's own values alone, and puts Java's before theirs, where the last one wins.
func withCAEnv(env []string) []string {
	index := map[string]int{}
	for i, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		index[name] = i
	}
	out := slices.Clone(env)
	for name, file := range containerCAEnv {
		if _, ok := index[name]; !ok {
			out = append(out, name+"="+ContainerCADir+"/"+file)
		}
	}
	if i, ok := index[javaOptions]; !ok {
		out = append(out, javaOptions+"="+javaStore)
	} else if value := strings.TrimPrefix(env[i], javaOptions+"="); !strings.Contains(value, javaStore) {
		out[i] = strings.TrimSpace(javaOptions + "=" + javaStore + " " + value)
	}
	slices.Sort(out[len(env):])
	return out
}

func bindMount(source, destination string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{
		"destination": destination, "source": source, "type": "bind",
		"options": []string{"rbind", "ro", "nosuid", "nodev", "noexec"},
	})
	return b
}

type certFile struct {
	root, name string
	original   []byte
	block      []byte
	modTime    time.Time
}

// trustSystem adds the CA to the system bundles below root, for clients that read no variable. The image controls
// these paths, so every access goes through os.Root.
func trustSystem(root string, ca []byte, build bool) ([]certFile, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	block := slices.Concat([]byte("\n# daiv egress CA\n"), bytes.TrimSpace(ca), []byte("\n# end of daiv egress CA\n"))
	// apk would take the change for the user's own, and not upgrade the file.
	edit := !build || !hasApk(r)
	var files []certFile
	var errs []error
	for _, name := range systemCertFiles {
		content, st, err := readSystemCerts(r, name)
		if err != nil {
			errs = append(errs, err)
		}
		if st == nil {
			continue
		}
		f := certFile{root: root, name: name, block: block, modTime: st.ModTime()}
		f.original = bytes.ReplaceAll(content, block, nil)
		if edit && len(f.original) == len(content) {
			if err := writeSystemCerts(r, name, os.O_APPEND, block); err != nil {
				errs = append(errs, err)
			}
		}
		files = append(files, f)
	}
	return files, errors.Join(errs...)
}

func hasApk(r *os.Root) bool {
	for _, db := range []string{"lib/apk/db/installed", "usr/lib/apk/db/installed"} {
		if _, err := r.Stat(db); err == nil {
			return true
		}
	}
	return false
}

// trustOwnSystem is for the engine's own git, which reads only the system bundle.
func trustOwnSystem(root, caDir string) error {
	ca, err := os.ReadFile(filepath.Join(caDir, CACertFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = trustSystem(root, ca, false)
	return err
}

// restore takes the CA out again, and the file's old time back if the step left it alone, so no layer gets it.
func (f certFile) restore() error {
	r, err := os.OpenRoot(f.root)
	if err != nil {
		return err
	}
	defer r.Close()
	content, st, err := readSystemCerts(r, f.name)
	if err != nil || st == nil || !bytes.Contains(content, f.block) {
		return err
	}
	content = bytes.ReplaceAll(content, f.block, nil)
	if err := writeSystemCerts(r, f.name, os.O_TRUNC, content); err != nil {
		return err
	}
	modTime := st.ModTime()
	if bytes.Equal(content, f.original) {
		modTime = f.modTime
	}
	return r.Chtimes(f.name, time.Time{}, modTime)
}

// readSystemCerts returns a nil FileInfo for a bundle that is not there, or that is not a file of a sane size.
func readSystemCerts(r *os.Root, name string) ([]byte, fs.FileInfo, error) {
	if st, err := r.Stat(name); err != nil || !st.Mode().IsRegular() || st.Size() > maxSystemCerts {
		return nil, nil, nil
	}
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	content, err := io.ReadAll(io.LimitReader(f, maxSystemCerts))
	if err != nil {
		return nil, nil, err
	}
	return content, st, nil
}

func writeSystemCerts(r *os.Root, name string, flag int, content []byte) error {
	f, err := r.OpenFile(name, os.O_WRONLY|syscall.O_NONBLOCK|flag, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(content)
	return errors.Join(err, f.Close())
}

// bundleWithImageCerts adds the certificates that only the image trusts, such as a company's CA, because most of the
// variables replace the image's bundle. It returns nil when there are none.
func bundleWithImageCerts(bundle string, files []certFile) ([]byte, error) {
	out, err := os.ReadFile(bundle)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for c := range certificates(out) {
		seen[string(c.Bytes)] = true
	}
	added := false
	for _, f := range files {
		for c := range certificates(f.original) {
			if !seen[string(c.Bytes)] {
				seen[string(c.Bytes)], added = true, true
				out = append(out, pem.EncodeToMemory(&pem.Block{Type: c.Type, Bytes: c.Bytes})...)
			}
		}
	}
	if !added {
		return nil, nil
	}
	return out, nil
}

func certificates(b []byte) func(func(*pem.Block) bool) {
	return func(yield func(*pem.Block) bool) {
		for {
			var c *pem.Block
			if c, b = pem.Decode(b); c == nil {
				return
			}
			if c.Type == "CERTIFICATE" && !yield(c) {
				return
			}
		}
	}
}

func readObject(path string) (map[string]json.RawMessage, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var o map[string]json.RawMessage
	if err := json.Unmarshal(b, &o); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return o, nil
}

func writeObject(path string, o map[string]json.RawMessage) error {
	b, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

func unmarshalField(o map[string]json.RawMessage, name string, v any) error {
	if len(o[name]) == 0 {
		return nil
	}
	if err := json.Unmarshal(o[name], v); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func setField(o map[string]json.RawMessage, name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	o[name] = b
	return nil
}
