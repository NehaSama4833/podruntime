// Command loadgen is a closed-loop load generator for the demo model server.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"
)

type result struct {
	Label       string         `json:"label,omitempty"`
	Concurrency int            `json:"concurrency"`
	Seconds     float64        `json:"seconds"`
	Requests    int            `json:"requests"`
	Errors      int            `json:"errors"`
	RPS         float64        `json:"rps"`
	P50         float64        `json:"p50_ms"`
	P90         float64        `json:"p90_ms"`
	P99         float64        `json:"p99_ms"`
	Max         float64        `json:"max_ms"`
	Server      map[string]any `json:"server"`
}

func main() {
	socket := flag.String("socket", "model.sock", "server's unix socket")
	conc := flag.Int("c", 2, "concurrent clients")
	dur := flag.Duration("d", 10*time.Second, "measured time")
	warm := flag.Duration("warmup", time.Second, "time thrown away first")
	wait := flag.Duration("wait", 60*time.Second, "how long to wait for the server")
	once := flag.Bool("once", false, "send one request, print the reply and exit")
	label := flag.String("label", "", "copied into the result")
	flag.Parse()

	client := &http.Client{Transport: &http.Transport{
		MaxIdleConnsPerHost: *conc,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", *socket)
		},
	}}
	health, err := waitReady(client, *wait)
	if err != nil {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(1)
	}
	if *once {
		resp, err := client.Post("http://pod/infer?seed=42", "", nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, "loadgen:", err)
			os.Exit(1)
		}
		defer resp.Body.Close()
		io.Copy(os.Stdout, resp.Body)
		return
	}

	var (
		mu        sync.Mutex
		latencies []float64
		errs      int
		wg        sync.WaitGroup
	)
	measureFrom := time.Now().Add(*warm)
	until := measureFrom.Add(*dur)
	for w := 0; w < *conc; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for seed := w; time.Now().Before(until); seed += *conc {
				start := time.Now()
				err := infer(client, seed)
				if start.Before(measureFrom) {
					continue
				}
				mu.Lock()
				if err != nil {
					errs++
				} else {
					latencies = append(latencies, float64(time.Since(start).Microseconds())/1000)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(measureFrom).Seconds()
	slices.Sort(latencies)
	pct := func(p float64) float64 {
		if len(latencies) == 0 {
			return 0
		}
		return latencies[int(p*float64(len(latencies)-1))]
	}
	json.NewEncoder(os.Stdout).Encode(result{
		Label: *label, Concurrency: *conc, Seconds: elapsed,
		Requests: len(latencies), Errors: errs, RPS: float64(len(latencies)) / elapsed,
		P50: pct(0.50), P90: pct(0.90), P99: pct(0.99), Max: pct(1), Server: health,
	})
}

func infer(c *http.Client, seed int) error {
	resp, err := c.Post(fmt.Sprintf("http://pod/infer?seed=%d", seed), "", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

func waitReady(c *http.Client, limit time.Duration) (map[string]any, error) {
	deadline := time.Now().Add(limit)
	for {
		resp, err := c.Get("http://pod/healthz")
		if err == nil {
			defer resp.Body.Close()
			var h map[string]any
			return h, json.NewDecoder(resp.Body).Decode(&h)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("server not ready after %s: %w", limit, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
