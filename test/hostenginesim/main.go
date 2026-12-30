/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Command hostenginesim is the host engine of the metalruntime suite of
// hack/e2e-host-agent.sh. "serve" is an OpenAI-compatible engine the agent
// runs for a binary MetalRuntime: it answers only to the model name it was
// given, only once the model file it was given exists, and /health and /ready
// answer 503 until --loading has passed. POST /fail-ready and /pass-ready
// turn /ready to 503 and back. POST /v1/systemone is a route outside the
// common OpenAI-compatible set, which only a MetalRuntime that declares it
// gets through the agent's ingress. "daemon" is a server for a daemon MetalRuntime:
// it serves every model loaded into it under --api-prefix, and answers 503
// for any other; "load" and "unload" load a model into it and unload it, and
// it logs each. "model-file" serves a model file for the agent to download.
// "get" and "post" request a URL and exit 0 on a status of 200-399, for exec
// probes and for the suite.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// replyPrefix starts every chat reply of serve, and daemonReplyPrefix every
// one of daemon, before the last user message.
const (
	replyPrefix       = "metalruntime-engine: "
	daemonReplyPrefix = "metalruntime-daemon: "
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: hostenginesim serve|daemon|load|unload|model-file|get|post [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(os.Args[2:])
	case "daemon":
		err = serveDaemon(os.Args[2:])
	case "load", "unload":
		err = daemonCommand(os.Args[1], os.Args[2:])
	case "model-file":
		err = serveModelFile(os.Args[2:])
	case "get", "post":
		err = request(os.Args[1], os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "hostenginesim:", err)
		os.Exit(1)
	}
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
}

// chatCompletion is an OpenAI chat completion, its fields in OpenAI's order.
type chatCompletion struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Choices []chatChoice `json:"choices"`
}

type chatChoice struct {
	Index        int         `json:"index"`
	Message      chatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

func serve(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	modelPath := flags.String("model", "", "model file the engine loads")
	host := flags.String("host", "127.0.0.1", "listen address")
	port := flags.Int("port", 0, "listen port")
	servedModel := flags.String("served-model", "", "the only model name the engine answers to")
	loading := flags.Duration("loading", 0, "how long /health and /ready answer 503 after the start")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if _, err := os.Stat(*modelPath); err != nil {
		return fmt.Errorf("model: %w", err)
	}
	if *servedModel == "" || *port == 0 {
		return errors.New("--served-model and --port are required")
	}
	fmt.Printf("serving %s as %q on %s:%d\n", *modelPath, *servedModel, *host, *port)

	loadedAt := time.Now().Add(*loading)
	var readyFailing atomic.Bool
	health := func(w http.ResponseWriter, failing bool) {
		switch {
		case time.Now().Before(loadedAt):
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "loading"})
		case failing:
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "not ready"})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { health(w, false) })
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) { health(w, readyFailing.Load()) })
	mux.HandleFunc("POST /fail-ready", func(w http.ResponseWriter, _ *http.Request) {
		readyFailing.Store(true)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /pass-ready", func(w http.ResponseWriter, _ *http.Request) {
		readyFailing.Store(false)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"data":   []map[string]any{{"id": *servedModel, "object": "model", "owned_by": "hostenginesim"}},
		})
	})
	mux.HandleFunc("POST /v1/systemone", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"model": *servedModel, "answers": map[string]any{},
			"engine": "metalruntime-engine systemone"})
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, openAIError("invalid request body: "+err.Error()))
			return
		}
		if req.Model != *servedModel {
			writeJSON(w, http.StatusNotFound, openAIError(fmt.Sprintf("model %q is not served; this engine serves %q",
				req.Model, *servedModel)))
			return
		}
		writeJSON(w, http.StatusOK, completion(req, replyPrefix))
	})
	srv := &http.Server{
		Addr:              net.JoinHostPort(*host, strconv.Itoa(*port)),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return srv.ListenAndServe()
}

// completion answers req with prefix and its last user message.
func completion(req chatRequest, prefix string) chatCompletion {
	last := ""
	for _, m := range req.Messages {
		if m.Role == "user" {
			last = m.Content
		}
	}
	return chatCompletion{
		ID:      "chatcmpl-hostenginesim",
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []chatChoice{{
			Message:      chatMessage{Role: "assistant", Content: prefix + last},
			FinishReason: "stop",
		}},
	}
}

// daemonModelRequest is the body of the daemon's load and unload routes.
type daemonModelRequest struct {
	Model string `json:"model"`
}

// serveDaemon serves the models loaded into it: POST /admin/load and
// /admin/unload take {"model": ...} and log "loaded MODEL" or "unloaded
// MODEL"; <api-prefix>/models lists the loaded models and
// <api-prefix>/chat/completions answers for a loaded one and 503s for any
// other.
func serveDaemon(args []string) error {
	flags := flag.NewFlagSet("daemon", flag.ContinueOnError)
	listen := flags.String("listen", "127.0.0.1:10100", "listen address")
	apiPrefix := flags.String("api-prefix", "/v1", "path the OpenAI-compatible routes are served under")
	if err := flags.Parse(args); err != nil {
		return err
	}
	var mu sync.Mutex
	loaded := map[string]bool{}
	setLoaded := func(on bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var req daemonModelRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model == "" {
				writeJSON(w, http.StatusBadRequest, openAIError("want {\"model\": NAME}"))
				return
			}
			mu.Lock()
			loaded[req.Model] = on
			mu.Unlock()
			if on {
				fmt.Printf("loaded %s\n", req.Model)
			} else {
				fmt.Printf("unloaded %s\n", req.Model)
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("POST /admin/load", setLoaded(true))
	mux.HandleFunc("POST /admin/unload", setLoaded(false))
	mux.HandleFunc("GET "+*apiPrefix+"/models", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		var data []map[string]any
		for model, on := range loaded {
			if on {
				data = append(data, map[string]any{"id": model, "object": "model", "owned_by": "hostenginesim"})
			}
		}
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
	})
	mux.HandleFunc("POST "+*apiPrefix+"/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, openAIError("invalid request body: "+err.Error()))
			return
		}
		mu.Lock()
		on := loaded[req.Model]
		mu.Unlock()
		if !on {
			writeJSON(w, http.StatusServiceUnavailable, openAIError(fmt.Sprintf("model %q is not loaded", req.Model)))
			return
		}
		writeJSON(w, http.StatusOK, completion(req, daemonReplyPrefix))
	})
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}

// daemonCommand loads a model into the daemon on --port, or unloads it.
func daemonCommand(command string, args []string) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	port := flags.Int("port", 10100, "the daemon's port on 127.0.0.1")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return fmt.Errorf("usage: hostenginesim %s [--port N] MODEL", command)
	}
	body, err := json.Marshal(daemonModelRequest{Model: flags.Arg(0)})
	if err != nil {
		return err
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/admin/%s", *port, command)
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(url, "application/json", bytes.NewReader(body)) //nolint:gosec // G107: the suite's daemon
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("%s %s: status %d", command, flags.Arg(0), resp.StatusCode)
	}
	return nil
}

func serveModelFile(args []string) error {
	flags := flag.NewFlagSet("model-file", flag.ContinueOnError)
	listen := flags.String("listen", "127.0.0.1:8001", "listen address")
	size := flags.Int("size", 1<<20, "model file size in bytes")
	if err := flags.Parse(args); err != nil {
		return err
	}
	content := bytes.Repeat([]byte{0x47}, *size)
	mux := http.NewServeMux()
	mux.HandleFunc("/model.gguf", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "model.gguf", time.Unix(0, 0), bytes.NewReader(content))
	})
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}

// request sends one GET or POST to the URL in args and fails unless the
// status is 200-399.
func request(method string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: hostenginesim %s URL", method)
	}
	client := http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequest(strings.ToUpper(method), args[0], nil) //nolint:gosec // G704: the suite's own URL
	if err != nil {
		return err
	}
	resp, err := client.Do(req) //nolint:gosec // G704: the suite's own URL
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("%s %s: status %d", method, args[0], resp.StatusCode)
	}
	return nil
}

func openAIError(message string) map[string]any {
	return map[string]any{"error": map[string]any{"message": message, "type": "invalid_request_error"}}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
