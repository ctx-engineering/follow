// Synthetic net/http client used by the transparent-capture test; no proxy adapter.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	client := &http.Client{Timeout: 4 * time.Second}
	req, err := http.NewRequest("POST", os.Args[1], strings.NewReader(os.Args[2]))
	if err == nil {
		req.Header.Set("X-Follow-Probe", "synthetic")
		var res *http.Response
		res, err = client.Do(req)
		if err == nil {
			defer res.Body.Close()
			var body []byte
			body, err = io.ReadAll(io.LimitReader(res.Body, 65537))
			if err == nil {
				json.NewEncoder(os.Stdout).Encode(map[string]any{
					"status": res.StatusCode, "body": string(body),
					"header": res.Header.Get("X-Follow-Probe"),
				})
				return
			}
		}
	}
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
