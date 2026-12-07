package proxy

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lanesket/llm.log/internal/provider"
	"github.com/lanesket/llm.log/internal/provider/wire"
	"github.com/lanesket/llm.log/internal/storage"
)

// litellmProvider is the provider used for reverse mode. Requests are sent to
// an explicit upstream URL (for example an LLM Gateway), so the domain is not
// looked up in the registry.
type litellmProvider struct{}

func (litellmProvider) Name() string      { return "litellm" }
func (litellmProvider) Domains() []string { return nil }
func (litellmProvider) Formats() []wire.Format {
	return []wire.Format{wire.AnthropicMessages, wire.ChatCompletions}
}

// reverseHandler forwards requests to a fixed upstream, records usage the same
// way the MITM proxy does, and returns the upstream response unchanged.
type reverseHandler struct {
	upstream *url.URL
	client   *http.Client
	store    *Proxy // reuses the batcher and save path
}

// NewReverseHandler returns an http.Handler that proxies to upstream (e.g.
// https://llm-gateway-admin.adobe.io) and records usage through the given
// store and price lookup. The returned Proxy must be shut down by the caller.
func NewReverseHandler(upstream string, store storage.Store, price PriceLookup) (http.Handler, *Proxy, error) {
	u, err := url.Parse(upstream)
	if err != nil {
		return nil, nil, err
	}
	p := &Proxy{
		store:        store,
		price:        price,
		saveQueue:    make(chan *storage.Record, saveQueueSize),
		stop:         make(chan struct{}),
		stopped:      make(chan struct{}),
		batchTimeout: saveBatchTimeout,
	}
	go p.runBatcher()
	h := &reverseHandler{
		upstream: u,
		client:   &http.Client{Timeout: 0}, // streaming responses can run for minutes
		store:    p,
	}
	return h, p, nil
}

func (h *reverseHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "ok\n")
		return
	}

	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		http.Error(w, "read request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	prov := litellmProvider{}
	format := provider.ResolveFormat(prov, r.URL.Path)
	matched := matchesAnyFormat(prov, r.URL.Path)
	modified := body
	if matched {
		if m, merr := format.ModifyRequest(body); merr != nil {
			log.Printf("warning: ModifyRequest failed for litellm: %v", merr)
		} else {
			modified = m
		}
	}

	target := *h.upstream
	target.Path = strings.TrimRight(h.upstream.Path, "/") + r.URL.Path
	target.RawQuery = r.URL.RawQuery

	out, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), bytes.NewReader(modified))
	if err != nil {
		http.Error(w, "build upstream request: "+err.Error(), http.StatusInternalServerError)
		return
	}
	copyHeaders(out.Header, r.Header)
	out.Header.Del("Accept-Encoding") // keep bodies uncompressed so we can parse them
	out.Host = h.upstream.Host
	out.ContentLength = int64(len(modified))

	state := &requestState{
		provider:    prov,
		format:      format,
		requestBody: body,
		startTime:   time.Now(),
		endpoint:    r.URL.Path,
		source:      detectSource(r.Header),
		unrecorded:  !matched,
	}

	resp, err := h.client.Do(out)
	if err != nil {
		http.Error(w, "upstream error: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	state.reportedCost = gatewayCost(resp.Header)

	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		h.streamAndRecord(w, resp, state)
		return
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Printf("error reading upstream response: %v", err)
		return
	}
	w.Write(respBody)
	h.record(state, resp.StatusCode, false, respBody)
}

// streamAndRecord copies an SSE response to the client as it arrives and
// parses the accumulated events once the stream ends.
func (h *reverseHandler) streamAndRecord(w http.ResponseWriter, resp *http.Response, state *requestState) {
	flusher, _ := w.(http.Flusher)
	var acc bytes.Buffer
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			acc.Write(buf[:n])
			w.Write(buf[:n])
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			break
		}
	}
	h.record(state, resp.StatusCode, true, acc.Bytes())
}

func (h *reverseHandler) record(state *requestState, status int, streaming bool, raw []byte) {
	if state.unrecorded {
		return
	}
	if streaming {
		events := ParseSSE(raw)
		result, err := state.format.ParseStream(events)
		if err != nil {
			log.Printf("parse error (litellm): %v", err)
			h.store.save(state, status, true, &wire.Result{ResponseBody: raw})
			return
		}
		h.store.save(state, status, true, result)
		return
	}
	result, err := state.format.Parse(raw)
	if err != nil {
		log.Printf("parse error (litellm): %v", err)
		h.store.save(state, status, false, &wire.Result{ResponseBody: raw})
		return
	}
	h.store.save(state, status, false, result)
}

var hopByHop = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true,
	"Proxy-Authorization": true, "Te": true, "Trailer": true,
	"Transfer-Encoding": true, "Upgrade": true,
}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		if hopByHop[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// matchesAnyFormat reports whether some wire format of the provider claims the path.
func matchesAnyFormat(p provider.Provider, path string) bool {
	for _, f := range p.Formats() {
		if f.MatchPath(path) {
			return true
		}
	}
	return false
}

// IsLLMPath reports whether a wire format claims the path, i.e. it is an API call the proxy records.
func IsLLMPath(path string) bool {
	return matchesAnyFormat(litellmProvider{}, path)
}

// gatewayCost reads the cost a LiteLLM gateway reports for a call (X-Litellm-Response-Cost), if any.
func gatewayCost(h http.Header) *float64 {
	v := h.Get("X-Litellm-Response-Cost")
	if v == "" {
		return nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return nil
	}
	return &f
}
