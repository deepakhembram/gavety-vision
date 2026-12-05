package main

// ctl.go - a tiny command-line client for the control API, so the owner can manage Vision from the host
// without curl or shell-quoting trouble (the control API is only reachable inside the container):
//
//   docker exec gavety_vision_core gavety-vision-core ctl GET /v1/public/settings
//   echo '{"http_enabled":true}' | docker exec -i gavety_vision_core gavety-vision-core ctl POST /v1/public/settings -
//
// The body is the last argument; "-" means "read it from standard input" (this avoids PowerShell/cmd quoting).
// It uses GAVETY_CORE_ADDR and GAVETY_CORE_TOKEN from the container's own environment.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// runCtl returns the process exit code: 0 on HTTP 2xx, 1 on an HTTP error, 2 on bad usage.
func runCtl(args []string, stdin io.Reader, stdout, stderr io.Writer, addr, token string) int {
	if len(args) < 2 || len(args) > 3 {
		fmt.Fprintln(stderr, "usage: gavety-vision-core ctl METHOD PATH [BODY|-]")
		return 2
	}
	method, path := strings.ToUpper(args[0]), args[1]
	if !strings.HasPrefix(path, "/") {
		fmt.Fprintln(stderr, "PATH must start with /")
		return 2
	}
	if token == "" {
		fmt.Fprintln(stderr, "GAVETY_CORE_TOKEN is not set")
		return 2
	}
	var body io.Reader
	if len(args) == 3 {
		if args[2] == "-" {
			b, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
			if err != nil {
				fmt.Fprintln(stderr, "cannot read stdin:", err)
				return 2
			}
			body = bytes.NewReader(b)
		} else {
			body = strings.NewReader(args[2])
		}
	}
	req, err := http.NewRequest(method, "http://"+addr+path, body)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req) // /v1/apply can take minutes
	if err != nil {
		fmt.Fprintln(stderr, "cannot reach the control API:", err)
		return 1
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	var pretty bytes.Buffer
	if json.Indent(&pretty, b, "", "  ") == nil {
		b = pretty.Bytes()
	}
	fmt.Fprintln(stdout, strings.TrimRight(string(b), "\n"))
	if resp.StatusCode/100 != 2 {
		fmt.Fprintf(stderr, "HTTP %d\n", resp.StatusCode)
		return 1
	}
	return 0
}
