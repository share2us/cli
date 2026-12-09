//go:build e2e_staging

// Command apicall sends one authenticated request as the device whose credentials are in
// $XDG_CONFIG_HOME/share2us (staging E2E helper for calls the CLI has no command for).
// Prints "<status>" on the first line, then the body.
//
//	apicall METHOD /v1/path ['{"json":"body"}']
package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	clicore "github.com/share2us/cli-core"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: apicall METHOD /path [json]")
		os.Exit(2)
	}
	cred, err := clicore.LoadCredential()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var body io.Reader
	if len(os.Args) > 3 {
		body = bytes.NewBufferString(os.Args[3])
	}
	req, _ := http.NewRequest(os.Args[1], cred.APIBase+os.Args[2], body)
	req.Header.Set("Authorization", "Bearer "+cred.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	fmt.Printf("%d\n%s\n", resp.StatusCode, b)
}
