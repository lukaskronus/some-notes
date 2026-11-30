package main

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var PORT = "12082"

var uriRegex = regexp.MustCompile(`URI=(?:"([^"]+)"|'([^']+)')`)

// ---------- Payload sniffing ----------

type MediaKind int

const (
	KindUnknown MediaKind = iota
	KindTS
	KindFMP4Init
	KindFMP4Media
	KindKey
)

func (k MediaKind) MimeType() string {
	switch k {
	case KindTS:
		return "video/MP2T"
	case KindFMP4Init, KindFMP4Media:
		return "video/mp4"
	case KindKey:
		return "application/octet-stream"
	}
	return "application/octet-stream"
}

// isBoxAt reports whether data[i:i+4] is a known fMP4 box type.
func isBoxAt(data []byte, i int) bool {
	if i+8 > len(data) {
		return false
	}
	t := string(data[i+4 : i+8])
	switch t {
	case "ftyp", "moof", "mdat", "styp", "sidx", "moov", "free", "skip", "emsg":
		return true
	}
	return false
}

// findBox scans for any known fMP4 box start within the window.
// Returns the offset of the box (the 4-byte size prefix) or -1.
func findBox(data []byte, maxScan int) int {
	n := len(data)
	if maxScan <= 0 || maxScan > n-8 {
		maxScan = n - 8
	}
	for i := 0; i < maxScan; i++ {
		if isBoxAt(data, i) {
			// sanity: declared size must be plausible (>=8, <= 2^31)
			if i+4 <= n {
				sz := binary.BigEndian.Uint32(data[i : i+4])
				if sz == 0 || sz == 1 || (sz >= 8 && sz < 1<<30) {
					return i
				}
			}
			return i
		}
	}
	return -1
}

// findTSOffset scans for 3 consecutive 0x47 sync bytes at stride 188.
func findTSOffset(data []byte, maxScan int) int {
	n := len(data)
	if n < 188*3 {
		return -1
	}
	if maxScan <= 0 || maxScan > n-188*2 {
		maxScan = n - 188*2
	}
	for i := 0; i < maxScan; i++ {
		if data[i] != 0x47 {
			continue
		}
		ok := true
		for j := 1; j < 3; j++ {
			if data[i+j*188] != 0x47 {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

// unwrapTextChunk tries to base64-decode the largest tEXt/zTXt/iTXt payload
// inside a PNG. Returns decoded bytes if it looks like media, else nil.
func unwrapTextChunk(png []byte) []byte {
	// Very lenient: find the largest run of base64 chars in the file.
	// PNG tEXt chunks: keyword\0text, keyword\0text... padded with spaces/zeros.
	var best []byte
	i := 0
	for i < len(png) {
		// skip until base64 alphabet
		for i < len(png) && !isB64(png[i]) {
			i++
		}
		start := i
		for i < len(png) && (isB64(png[i]) || png[i] == '=') {
			i++
		}
		if i-start > len(best) && i-start > 256 {
			cand := png[start:i]
			if len(cand)%4 != 0 {
				cand = cand[:len(cand)-(len(cand)%4)]
			}
			dec, err := base64.StdEncoding.DecodeString(string(cand))
			if err == nil && looksLikeMedia(dec) {
				best = dec
			}
		}
	}
	return best
}

func isB64(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') || b == '+' || b == '/'
}

func looksLikeMedia(b []byte) bool {
	if len(b) < 16 {
		return false
	}
	if b[0] == 0x47 {
		if len(b) >= 188*3 && b[188] == 0x47 && b[376] == 0x47 {
			return true
		}
	}
	if isBoxAt(b, 0) {
		return true
	}
	return false
}

// unwrapImage detects and strips any known image wrapper, returning the
// underlying media bytes, its kind, and whether the caller should continue
// streaming any remaining body bytes after the initial buffer.
// streamRest is false only for fully-extracted payloads (e.g. base64 decode)
// that are not a view into the original response body.
// Never returns a nil payload — on total failure it returns the original
// data with KindUnknown and streamRest=true.
func unwrapImage(data []byte) (payload []byte, kind MediaKind, streamRest bool) {
	n := len(data)
	if n < 8 {
		return data, KindUnknown, true
	}

	// 1. Already media at offset 0?
	if k := kindAtZero(data); k != KindUnknown {
		return data, k, true
	}

	// 2. PNG wrapper
	if data[0] == 0x89 && string(data[1:4]) == "PNG" {
		// 2a. IEND-anchored append
		if idx := bytes.LastIndex(data, []byte("IEND")); idx >= 0 && idx+8 <= n {
			tail := data[idx+8:]
			if len(tail) >= 8 {
				if k := kindAtZero(tail); k != KindUnknown {
					return tail, k, true
				}
				if off := findBox(tail, 2<<20); off >= 0 {
					return tail[off:], kindFromBox(tail[off:]), true
				}
				if off := findTSOffset(tail, 2<<20); off >= 0 {
					return tail[off:], KindTS, true
				}
			}
		}
		// 2b. base64-encoded payload inside a text chunk (fully extracted)
		if dec := unwrapTextChunk(data); dec != nil {
			return dec, kindAtZero(dec), false
		}
	}

	// 3. JPEG wrapper
	if data[0] == 0xFF && data[1] == 0xD8 {
		if idx := bytes.LastIndex(data, []byte{0xFF, 0xD9}); idx >= 0 && idx+2 <= n {
			tail := data[idx+2:]
			if len(tail) >= 8 {
				if k := kindAtZero(tail); k != KindUnknown {
					return tail, k, true
				}
				if off := findBox(tail, 2<<20); off >= 0 {
					return tail[off:], kindFromBox(tail[off:]), true
				}
			}
		}
	}

	// 4. GIF wrapper
	if string(data[0:3]) == "GIF" {
		if idx := bytes.LastIndexByte(data, 0x3B); idx >= 0 && idx+1 < n {
			tail := data[idx+1:]
			if off := findBox(tail, 2<<20); off >= 0 {
				return tail[off:], kindFromBox(tail[off:]), true
			}
			if k := kindAtZero(tail); k != KindUnknown {
				return tail, k, true
			}
		}
	}

	// 5. WebP / RIFF wrapper
	if string(data[0:4]) == "RIFF" && n > 12 && string(data[8:12]) == "WEBP" {
		if idx := bytes.Index(data[12:], []byte("WEBP")); idx >= 0 {
			tail := data[12+idx:]
			if off := findBox(tail, 2<<20); off >= 0 {
				return tail[off:], kindFromBox(tail[off:]), true
			}
		}
	}

	// 6. Junk prefix — brute scan the whole first 4 MB
	window := n
	if window > 4<<20 {
		window = 4 << 20
	}
	if off := findBox(data, window); off >= 0 {
		return data[off:], kindFromBox(data[off:]), true
	}
	if off := findTSOffset(data, window); off >= 0 {
		return data[off:], KindTS, true
	}

	// 7. Give up — return raw. Better than dropping the segment.
	return data, KindUnknown, true
}

func kindAtZero(b []byte) MediaKind {
	if len(b) < 8 {
		return KindUnknown
	}
	if b[0] == 0x47 && len(b) >= 188 && b[188] == 0x47 && b[376] == 0x47 {
		return KindTS
	}
	if len(b) >= 8 {
		t := string(b[4:8])
		switch t {
		case "ftyp", "styp":
			return KindFMP4Init
		case "moof", "mdat", "sidx":
			return KindFMP4Media
		}
	}
	return KindUnknown
}

func kindFromBox(b []byte) MediaKind {
	if len(b) < 8 {
		return KindUnknown
	}
	switch string(b[4:8]) {
	case "ftyp", "styp":
		return KindFMP4Init
	case "moof", "mdat", "sidx":
		return KindFMP4Media
	}
	return KindUnknown
}

// ---------- Playlist rewriting ----------

func rewriteM3U8(content, originalURL, referer, ua string) string {
	lines := strings.Split(content, "\n")
	var out []string
	baseURL, _ := url.Parse(originalURL)

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			out = append(out, line)
			continue
		}

		lower := strings.ToLower(trimmed)

		// Route by tag
		var endpoint string
		switch {
		case strings.HasPrefix(lower, "#ext-x-key"):
			endpoint = "/key"
		case strings.HasPrefix(lower, "#ext-x-map"):
			endpoint = "/init"
		case strings.HasPrefix(lower, "#ext-x-media") || strings.HasPrefix(lower, "#ext-x-i-frame-stream-inf"):
			// MEDIA URI is usually another m3u8; I-FRAME-STREAM-INF URI is an m3u8 too
			endpoint = "/m3u8"
		case strings.HasPrefix(lower, "#"):
			// non-URI tag
			out = append(out, line)
			continue
		default:
			// bare URI line
		}

		match := uriRegex.FindStringSubmatchIndex(trimmed)
		if match != nil {
			var uri string
			if match[2] != -1 {
				uri = trimmed[match[2]:match[3]]
			} else {
				uri = trimmed[match[4]:match[5]]
			}
			if strings.HasPrefix(uri, "data:") {
				out = append(out, line)
				continue
			}
			if endpoint == "" {
				endpoint = endpointForURI(uri)
			}
			abs, _ := url.Parse(uri)
			absolute := baseURL.ResolveReference(abs).String()
			proxy := proxyURL(endpoint, absolute, referer, ua)
			prefix := trimmed[:match[0]]
			suffix := trimmed[match[1]:]
			out = append(out, fmt.Sprintf(`%sURI="%s"%s`, prefix, proxy, suffix))
			continue
		}

		// bare URL line
		abs, _ := url.Parse(trimmed)
		absolute := baseURL.ResolveReference(abs).String()
		if endpoint == "" {
			endpoint = endpointForURI(absolute)
		}
		out = append(out, proxyURL(endpoint, absolute, referer, ua))
	}
	return strings.Join(out, "\n")
}

func endpointForURI(uri string) string {
	l := strings.ToLower(uri)
	if i := strings.IndexByte(l, '?'); i >= 0 {
		l = l[:i]
	}
	if strings.HasSuffix(l, ".m3u8") || strings.HasSuffix(l, ".m3u") {
		return "/m3u8"
	}
	return "/media" // everything else gets sniffed
}

func proxyURL(endpoint, absolute, referer, ua string) string {
	q := url.Values{}
	q.Set("url", absolute)
	if referer != "" {
		q.Set("referer", referer)
	}
	if ua != "" {
		q.Set("ua", ua)
	}
	return fmt.Sprintf("http://127.0.0.1:%s%s?%s", PORT, endpoint, q.Encode())
}

// ---------- HTTP ----------

func main() {
	if v := os.Getenv("PROXY_PORT"); v != "" {
		PORT = v
	}
	if len(os.Args) > 1 {
		if _, err := strconv.Atoi(os.Args[1]); err == nil {
			PORT = os.Args[1]
		}
	}

	client := &http.Client{
		Timeout: 45 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     30 * time.Second,
		},
	}

	fetch := func(r *http.Request, targetURL string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(r.Context(), "GET", targetURL, nil)
		if err != nil {
			return nil, err
		}
		if ref := r.URL.Query().Get("referer"); ref != "" {
			req.Header.Set("Referer", ref)
		}
		if ua := r.URL.Query().Get("ua"); ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		// Honor Range for seeking
		if rng := r.Header.Get("Range"); rng != "" {
			req.Header.Set("Range", rng)
		}
		return client.Do(req)
	}

	// /m3u8 — playlist
	http.HandleFunc("/m3u8", func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("url")
		if target == "" {
			http.Error(w, "missing url", http.StatusBadRequest)
			return
		}
		resp, err := fetch(r, target)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			http.Error(w, "upstream "+resp.Status, resp.StatusCode)
			return
		}
		body, _ := io.ReadAll(resp.Body)
		rewritten := rewriteM3U8(string(body),
			target,
			r.URL.Query().Get("referer"),
			r.URL.Query().Get("ua"))

		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write([]byte(rewritten))
	})

	// /media — generic segment (sniffs everything)
	// /init and /ts are kept as aliases for backward compatibility
	mediaHandler := func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("url")
		if target == "" {
			http.Error(w, "missing url", http.StatusBadRequest)
			return
		}
		resp, err := fetch(r, target)
		if err != nil {
			// silent, player has moved on
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			http.Error(w, "upstream "+resp.Status, resp.StatusCode)
			return
		}

		// Read enough to sniff reliably. 4 MB is plenty for any wrapper.
		buf := make([]byte, 4<<20)
		n, readErr := io.ReadFull(resp.Body, buf)
		if readErr != nil && readErr != io.ErrUnexpectedEOF && readErr != io.EOF {
			http.Error(w, readErr.Error(), http.StatusBadGateway)
			return
		}
		buf = buf[:n]
		if len(buf) == 0 {
			http.Error(w, "empty upstream", http.StatusBadGateway)
			return
		}

		payload, kind, streamRest := unwrapImage(buf)

		// If the payload is suspiciously small AND came wrapped, it's probably
		// an error/placeholder image. Return 502 so mpv retries.
		if kind == KindUnknown && len(payload) < 1024 {
			http.Error(w, "upstream placeholder", http.StatusBadGateway)
			return
		}

		h := w.Header()
		h.Set("Content-Type", kind.MimeType())
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Cache-Control", "no-store, no-cache, must-revalidate")
		h.Set("Pragma", "no-cache")
		if resp.Header.Get("Content-Range") != "" {
			h.Set("Content-Range", resp.Header.Get("Content-Range"))
		}
		w.WriteHeader(resp.StatusCode)
		w.Write(payload)
		// Only continue streaming the remainder of the body when the payload
		// is a view into the original response (offset/prefix strip). Fully
		// extracted payloads (e.g. base64 decode) must not be followed by
		// trailing image bytes.
		if streamRest && readErr == nil {
			io.Copy(w, resp.Body)
		}
	}

	http.HandleFunc("/media", mediaHandler)
	http.HandleFunc("/ts", mediaHandler)
	http.HandleFunc("/init", mediaHandler)

	// /key — raw key bytes
	http.HandleFunc("/key", func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("url")
		if target == "" {
			http.Error(w, "missing url", http.StatusBadRequest)
			return
		}
		resp, err := fetch(r, target)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	})

	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("OK"))
	})

	fmt.Printf("[Proxy] listening on http://127.0.0.1:%s\n", PORT)
	log.Fatal(http.ListenAndServe("127.0.0.1:"+PORT, nil))
}
