// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2018 Hajime Hoshi
// SPDX-FileCopyrightText: 2026 andrylavr

package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"
)

const mainWasm = "main.wasm"

//go:embed index.html
var indexHTML string

var (
	flagHTTP        = flag.String("http", ":8080", "HTTP bind address to serve")
	flagTags        = flag.String("tags", "", "Build tags")
	flagAllowOrigin = flag.String("allow-origin", "", "Allow specified origin (or * for all origins) to make requests to this server")
	flagOverlay     = flag.String("overlay", "", "Overwrite source files with a JSON file (see https://pkg.go.dev/cmd/go for more details)")
	flagDirs        = flag.String("dirs", ".:common:static", "static file search directories (comma-separated)")
)

var (
	tmpOutputDir = ""
	waitChannel  = make(chan struct{})
)

func ensureTmpOutputDir() (string, error) {
	if tmpOutputDir != "" {
		return tmpOutputDir, nil
	}

	tmp, err := os.MkdirTemp("", "")
	if err != nil {
		return "", err
	}
	tmpOutputDir = tmp
	return tmpOutputDir, nil
}

type MultiDirHandler struct {
	dirs  []string
	cache sync.Map // кэш найденных путей
}

func NewMultiDirHandler(dirs []string) *MultiDirHandler {
	return &MultiDirHandler{dirs: dirs}
}

func (h *MultiDirHandler) FileExists(filePath string) (string, bool) {
	// Проверяем кэш
	if cached, ok := h.cache.Load(filePath); ok {
		fullPath := cached.(string)
		return fullPath, ok
	}

	// Поиск в директориях
	for _, dir := range h.dirs {
		candidate := filepath.Join(dir, filePath)
		if _, err := os.Stat(candidate); err == nil {
			// Нашли — кэшируем и отдаём
			h.cache.Store(filePath, candidate)
			return candidate, true
		}
	}

	return "", false
}

func (h *MultiDirHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	filePath := r.URL.Path
	if filePath == "" {
		http.Error(w, "No file specified", http.StatusBadRequest)
		return
	}

	if fullPath, ok := h.FileExists(filePath); ok {
		http.ServeFile(w, r, fullPath)
	} else {
		http.NotFound(w, r)
	}
}

func target() string {
	if flag.NArg() > 0 {
		return flag.Args()[0]
	}
	return "."
}

// goVersion fetches the current using Go's version.
// goVersion is different from runtime.Version(), which returns a Go version for this wasmserve build.
func goVersion() (string, error) {
	cmd := exec.Command("go", "list", "-f", "go{{.Module.GoVersion}}", target())

	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			log.Print(string(ee.Stderr))
			return "", fmt.Errorf("wasmserve: 'go list' failed: %w, %s", ee, ee.Stderr)
		}
		return "", fmt.Errorf("wasmserve: 'go list' failed: %w", err)
	}

	return strings.TrimSpace(string(out)), nil
}

func goBuild(outputPath string) error {
	absOutputPath, err := filepath.Abs(outputPath)
	if err != nil {
		return fmt.Errorf("abs path: %w", err)
	}

	args := []string{"build", "-o", absOutputPath}
	args = append(args, flag.Args()...)
	if *flagTags != "" {
		args = append(args, "-tags", *flagTags)
	}
	if *flagOverlay != "" {
		args = append(args, "-overlay", *flagOverlay)
	}

	log.Printf("go %s", strings.Join(args, " "))

	cmd := exec.Command("go", args...)
	cmd.Env = append(os.Environ(), "GOOS=js", "GOARCH=wasm")
	cmd.Dir, _ = os.Getwd()

	stdout, stderr := new(bytes.Buffer), new(bytes.Buffer)
	cmd.Stdout, cmd.Stderr = stdout, stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build failed:\n%s%s%w", stdout, stderr, err)
	}

	log.Printf("[OK] Built %s", absOutputPath)
	return nil
}

var reGoVersion = regexp.MustCompile(`^go(\d+)\.(\d+)(\.(\d+))?`)

// WasmExecJSURL returns the URL of wasm_exec.js for the given Go version like 'go1.23.4'.
func WasmExecJSURL(goVersion string) (string, error) {
	m := reGoVersion.FindStringSubmatch(goVersion)
	if len(m) == 0 {
		return "", fmt.Errorf("wasmserveutil: invalid Go version: %s", goVersion)
	}

	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])

	// go.mod might have a version without `.0` like `go1.22`. This version might not work as a part of URL.
	if (major > 1 || minor >= 22) && m[3] == "" {
		goVersion += ".0"
	}

	// The directory name was changed from `misc` to `lib` at Go 1.24.
	dir := "lib"
	if major == 1 && minor <= 23 {
		dir = "misc"
	}

	return fmt.Sprintf("https://go.googlesource.com/go/+/refs/tags/%s/%s/wasm/wasm_exec.js?format=TEXT", goVersion, dir), nil
}

func fetchWasmExecJS() ([]byte, error) {
	v, err := goVersion()
	if err != nil {
		return nil, err
	}

	url, err := WasmExecJSURL(v)
	if err != nil {
		return nil, err
	}

	// TODO: Cache the result.
	resp, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	content, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, resp.Body))
	if err != nil {
		return nil, err
	}

	return content, nil
}

func waitForUpdate(w http.ResponseWriter, r *http.Request) {
	waitChannel <- struct{}{}
	http.ServeContent(w, r, "", time.Now(), bytes.NewReader(nil))
}

func notifyWaiters(w http.ResponseWriter, r *http.Request) {
	for {
		select {
		case <-waitChannel:
		default:
			if w == nil || r == nil {
				return
			}
			http.ServeContent(w, r, "", time.Now(), bytes.NewReader(nil))
			return
		}
	}
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if *flagAllowOrigin != "" {
			w.Header().Set("Access-Control-Allow-Origin", *flagAllowOrigin)
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleIndex — index.html
func handleIndex(w http.ResponseWriter, r *http.Request) {
	var html string
	fullPath, ok := dirHandler.FileExists("index.html")
	if ok {
		b, err := os.ReadFile(fullPath)
		ok = err == nil
		if ok {
			html = string(b)
		}
	}
	if !ok {
		html = indexHTML
	}

	h := generateIndexHTML(tmpOutputDir, html)
	http.ServeContent(w, r, "index.html", time.Now(), bytes.NewReader([]byte(h)))
}

func generateIndexHTML(output, html string) string {
	firstArg := filepath.Join(output, mainWasm)
	fargs := make([]string, flag.NArg())
	copy(fargs, flag.Args())
	if len(fargs) == 0 {
		fargs = append(fargs, firstArg)
	} else {
		fargs[0] = firstArg
	}
	argv := make([]string, 0, len(fargs))
	for _, a := range fargs {
		argv = append(argv, `"`+template.JSEscapeString(a)+`"`)
	}
	h := strings.ReplaceAll(html, "{{.Argv}}", "["+strings.Join(argv, ", ")+"]")

	oenv := os.Environ()
	env := make([]string, 0, len(oenv))
	for _, e := range oenv {
		split := strings.SplitN(e, "=", 2)
		env = append(env, `"`+template.JSEscapeString(split[0])+`": "`+template.JSEscapeString(split[1])+`"`)
	}
	h = strings.ReplaceAll(h, "{{.Env}}", "{"+strings.Join(env, ", ")+"}")

	h = strings.ReplaceAll(h, "{{.MainWasm}}", `"`+template.JSEscapeString(mainWasm)+`"`)

	return h
}

// handleWasmExec — wasm_exec.js
func handleWasmExec(w http.ResponseWriter, r *http.Request) {
	if fullPath, ok := dirHandler.FileExists("wasm_exec.js"); ok {
		http.ServeFile(w, r, fullPath)
		return
	}

	// Ищем в GOROOT
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		log.Print(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	goroot := strings.TrimSpace(string(out))

	for _, dir := range []string{"lib/wasm", "misc/wasm"} {
		f := filepath.Join(goroot, dir, "wasm_exec.js")
		if _, err := os.Stat(f); err == nil {
			http.ServeFile(w, r, f)
			return
		}
	}

	// Fallback — внешний fetch
	content, err := fetchWasmExecJS()
	if err != nil {
		log.Print(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	http.ServeContent(w, r, "wasm_exec.js", time.Time{}, bytes.NewReader(content))
}

// handleMainWasm — main.wasm
func handleMainWasm(w http.ResponseWriter, r *http.Request) {
	output, _ := ensureTmpOutputDir() // assume ok
	if err := goBuild(filepath.Join(output, mainWasm)); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	f, _ := os.Open(filepath.Join(output, mainWasm))
	defer f.Close()
	http.ServeContent(w, r, mainWasm, time.Now(), f)
}

var dirHandler *MultiDirHandler

func init() {
	flag.Parse()

	dirs := strings.Split(*flagDirs, ":")
	dirHandler = NewMultiDirHandler(dirs)
}

func main() {
	tmpDir, err := ensureTmpOutputDir()
	if err != nil {
		log.Fatalf("Failed to create temporary directory: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	var server http.Server

	shutdown := make(chan struct{})
	go func() {
		sigint := make(chan os.Signal, 1)
		signal.Notify(sigint, os.Interrupt)
		<-sigint

		log.Printf("Shutting down server...")

		// Received an interrupt signal, shut down.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		err := server.Shutdown(ctx)
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("Error at server.Shutdown: %v", err)
		}
		close(shutdown)

		<-sigint
		// Hard exit on the second ctrl-c.
		os.Exit(0)
	}()

	mux := http.NewServeMux()

	mux.HandleFunc("/_wait", waitForUpdate)
	mux.HandleFunc("/_notify", notifyWaiters)

	mux.HandleFunc("/", handleIndex)
	mux.HandleFunc("/index.html", handleIndex)

	mux.HandleFunc("/wasm_exec.js", handleWasmExec)
	mux.HandleFunc("/main.wasm", handleMainWasm)

	server.Handler = corsMiddleware(mux)
	server.Addr = *flagHTTP

	log.Printf("Listening on %v", *flagHTTP)
	err = server.ListenAndServe()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("Error at server.ListenAndServe: %v", err)
	}

	<-shutdown

	log.Printf("Exiting")
}
