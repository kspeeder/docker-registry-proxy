package main

import (
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
)

var logger = log.Default()

const manifestProxiesEnv = "REGISTRY_MANIFEST_PROXIES"

type namedTransport struct {
	name      string
	transport http.RoundTripper
}

type manifestFallbackTransport struct {
	direct  http.RoundTripper
	proxies []namedTransport
	shuffle func(int) []int
}

func newManifestFallbackTransport(direct *http.Transport, rawProxyList string) (*manifestFallbackTransport, error) {
	transport := &manifestFallbackTransport{direct: direct}
	proxyValues := strings.Fields(strings.ReplaceAll(rawProxyList, ",", " "))
	for index, value := range proxyValues {
		proxyURL, err := url.Parse(value)
		if err != nil || proxyURL.Host == "" {
			return nil, fmt.Errorf("manifest proxy %d is not a valid URL", index+1)
		}
		switch proxyURL.Scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			return nil, fmt.Errorf("manifest proxy %d uses unsupported scheme %q", index+1, proxyURL.Scheme)
		}

		proxyTransport := direct.Clone()
		proxyTransport.Proxy = http.ProxyURL(proxyURL)
		transport.proxies = append(transport.proxies, namedTransport{
			name:      proxyURL.Scheme + "://" + proxyURL.Host,
			transport: proxyTransport,
		})
	}
	return transport, nil
}

func isManifestMetadataRequest(req *http.Request) bool {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return false
	}
	path := strings.TrimPrefix(req.URL.Path, "/v2/")
	repository, reference, found := strings.Cut(path, "/manifests/")
	return found && repository != "" && reference != "" && !strings.Contains(reference, "/")
}

func (transport *manifestFallbackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := transport.direct.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusTooManyRequests || len(transport.proxies) == 0 || !isManifestMetadataRequest(req) {
		return resp, err
	}

	shuffle := transport.shuffle
	if shuffle == nil {
		shuffle = rand.Perm
	}
	for _, proxyIndex := range shuffle(len(transport.proxies)) {
		proxy := transport.proxies[proxyIndex]
		logger.Printf("manifest upstream rate limited; retrying through proxy %s", proxy.name)

		proxyResp, proxyErr := proxy.transport.RoundTrip(req.Clone(req.Context()))
		if proxyErr != nil {
			logger.Printf("manifest proxy %s failed: %v", proxy.name, proxyErr)
			continue
		}
		if resp.Body != nil {
			resp.Body.Close()
		}
		resp = proxyResp
		if resp.StatusCode != http.StatusTooManyRequests {
			return resp, nil
		}
	}
	return resp, nil
}

type RevalidateWithHEAD struct {
	DefaultTransport http.RoundTripper
	Remaining        string
}

func (self *RevalidateWithHEAD) LogRoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := self.DefaultTransport.RoundTrip(req)
	if err == nil {
		remaining := resp.Header.Get("ratelimit-remaining")
		if remaining != "" && remaining != self.Remaining {
			logger.Printf("ratelimit-remaining: %s\n", remaining)
			self.Remaining = remaining
		}
	}
	return resp, err
}
func (self *RevalidateWithHEAD) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == "GET" {
		etag := req.Header.Get("If-None-Match")

		if etag != "" {
			req.Method = "HEAD"
			resp, err := self.LogRoundTrip(req)
			req.Method = "GET"

			if err != nil || resp.StatusCode != 200 {
				if err == nil && resp.StatusCode != 304 {
					resp.Header.Set("Content-Length", "0")
					resp.ContentLength = 0
				}
				return resp, err
			}

			newetag := resp.Header.Get("ETag")

			if newetag == etag {
				resp.StatusCode = 304
				resp.Status = "304 Not Modified"
				return resp, nil
			}
			if resp.Body != nil {
				resp.Body.Close()
			}
		}
	}
	return self.LogRoundTrip(req)
}

func newDockerReverseProxy(target *url.URL, transport http.RoundTripper) *httputil.ReverseProxy {
	r := httputil.NewSingleHostReverseProxy(target)
	//r.BufferPool = &proxyPool{}
	old := r.Director
	r.Director = func(req *http.Request) {
		old(req)
		req.RemoteAddr = ""
		// The host is changed here
		req.Host = target.Host
	}
	r.Transport = &RevalidateWithHEAD{
		DefaultTransport: transport,
	}

	return r
}

func main() {
	localAddr := "127.0.0.1:5000"

	dockerURL, _ := url.Parse("https://registry-1.docker.io")
	directTransport := http.DefaultTransport.(*http.Transport).Clone()
	manifestTransport, err := newManifestFallbackTransport(directTransport, os.Getenv(manifestProxiesEnv))
	if err != nil {
		logger.Fatalf("invalid %s: %v", manifestProxiesEnv, err)
	}
	if len(manifestTransport.proxies) != 0 {
		logger.Printf("manifest proxy fallback enabled with %d proxies", len(manifestTransport.proxies))
	}
	dockerReverse := newDockerReverseProxy(dockerURL, manifestTransport)
	proxyServer := &http.Server{
		Addr:    localAddr,
		Handler: dockerReverse,
	}
	defer proxyServer.Close()
	logger.Printf("start docker registry proxy server on %s\n", localAddr)
	proxyServer.ListenAndServe()
}
