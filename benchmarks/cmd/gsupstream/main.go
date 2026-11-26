// Command gsupstream is a fake OpenAI-compatible model upstream for the MaaS
// benchmark. It is NOT part of the system under test: run it outside the
// server's cgroup. Responses are fixed-size and deterministic.
//
//	POST /v1/chat/completions  stream=false: sleep -latency, return one choice with
//	                           -content-bytes of content and usage {-prompt-tokens, -completion-tokens}
//	                           stream=true:  -chunks SSE chunks, each after -chunk-interval, then a
//	                           usage chunk (when stream_options.include_usage) and [DONE]
//
// The request's "model" selects the profile: "long" uses -long-chunks /
// -long-interval (concurrent long-stream memory test); anything else uses the
// default profile.
//
//	gsupstream -listen 127.0.0.1:18091
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pillar/gostack/benchmarks/internal/benchdata"
)

type profile struct {
	chunks   int
	interval time.Duration
}

func main() {
	listen := flag.String("listen", "127.0.0.1:18091", "listen address")
	latency := flag.Duration("latency", benchdata.UpstreamLatencyMs*time.Millisecond, "non-stream: delay before the response")
	chunks := flag.Int("chunks", benchdata.UpstreamChunks, "stream: content chunks")
	interval := flag.Duration("chunk-interval", benchdata.UpstreamChunkIntervalMs*time.Millisecond, "stream: delay before each chunk")
	longChunks := flag.Int("long-chunks", benchdata.UpstreamLongChunks, "model long: chunks")
	longInterval := flag.Duration("long-interval", benchdata.UpstreamLongIntervalMs*time.Millisecond, "model long: delay before each chunk")
	promptTok := flag.Int("prompt-tokens", benchdata.UpstreamPromptTokens, "usage.prompt_tokens")
	complTok := flag.Int("completion-tokens", benchdata.UpstreamCompletionTokens, "usage.completion_tokens")
	contentBytes := flag.Int("content-bytes", benchdata.UpstreamContentBytes, "content bytes (non-stream message; split across stream chunks)")
	flag.Parse()

	content := strings.Repeat("x", *contentBytes)
	usage := fmt.Sprintf(`{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d}`, *promptTok, *complTok, *promptTok+*complTok)
	var served, streams atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model         string `json:"model"`
			Stream        bool   `json:"stream"`
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err := json.Unmarshal(b, &req); err != nil {
			http.Error(w, `{"error":{"message":"bad json","type":"invalid_request_error"}}`, http.StatusBadRequest)
			return
		}
		served.Add(1)
		id := fmt.Sprintf("chatcmpl-bench-%d", served.Load())
		if !req.Stream {
			time.Sleep(*latency)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":%q,"object":"chat.completion","created":1764000000,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":%s}`,
				id, req.Model, content, usage)
			return
		}
		streams.Add(1)
		defer streams.Add(-1)
		p := profile{*chunks, *interval}
		if req.Model == "long" {
			p = profile{*longChunks, *longInterval}
		}
		fl, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		piece := content[:max(1, len(content)/max(1, p.chunks))]
		for i := range p.chunks {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(p.interval):
			}
			role := ""
			if i == 0 {
				role = `"role":"assistant",`
			}
			if _, err := fmt.Fprintf(w, "data: {\"id\":%q,\"object\":\"chat.completion.chunk\",\"created\":1764000000,\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{%s\"content\":%q},\"finish_reason\":null}]}\n\n",
				id, req.Model, role, piece); err != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
		}
		fmt.Fprintf(w, "data: {\"id\":%q,\"object\":\"chat.completion.chunk\",\"created\":1764000000,\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n", id, req.Model)
		if req.StreamOptions.IncludeUsage {
			fmt.Fprintf(w, "data: {\"id\":%q,\"object\":\"chat.completion.chunk\",\"created\":1764000000,\"model\":%q,\"choices\":[],\"usage\":%s}\n\n", id, req.Model, usage)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"served":%d,"open_streams":%d}`, served.Load(), streams.Load())
	})
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("gsupstream on %s: latency %s, stream %d x %s, long %d x %s", *listen, *latency, *chunks, *interval, *longChunks, *longInterval)
	log.Fatal(srv.ListenAndServe())
}
