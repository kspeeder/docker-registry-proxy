package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type closeRecorder struct {
	io.Reader
	closed bool
}

func (body *closeRecorder) Close() error {
	body.closed = true
	return nil
}

func response(status int, body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       body,
	}
}

func TestManifest429RetriesThroughSelectedProxy(t *testing.T) {
	directCalls := 0
	proxyCalls := []int{0, 0}
	directBody := &closeRecorder{Reader: strings.NewReader("rate limited")}

	transport := &manifestFallbackTransport{
		direct: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			directCalls++
			return response(http.StatusTooManyRequests, directBody), nil
		}),
		proxies: []namedTransport{
			{name: "socks5://proxy-one:1080", transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				proxyCalls[0]++
				return response(http.StatusOK, http.NoBody), nil
			})},
			{name: "socks5://proxy-two:1080", transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				proxyCalls[1]++
				return response(http.StatusOK, http.NoBody), nil
			})},
		},
		choose: func(count int) int {
			if count != 2 {
				t.Fatalf("proxy count = %d, want 2", count)
			}
			return 1
		},
	}

	req, err := http.NewRequest(http.MethodGet, "https://registry-1.docker.io/v2/library/node/manifests/latest", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if directCalls != 1 || proxyCalls[0] != 0 || proxyCalls[1] != 1 {
		t.Fatalf("calls direct=%d proxy=%v, want direct=1 proxy=[0 1]", directCalls, proxyCalls)
	}
	if !directBody.closed {
		t.Fatal("direct 429 response body was not closed after proxy succeeded")
	}
}

func TestManifestFallbackIsLimitedToManifestMetadata(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
	}{
		{name: "blob", method: http.MethodGet, path: "/v2/library/node/blobs/sha256:abc"},
		{name: "registry root", method: http.MethodGet, path: "/v2/"},
		{name: "token", method: http.MethodGet, path: "/token"},
		{name: "manifest post", method: http.MethodPost, path: "/v2/library/node/manifests/latest"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proxyCalls := 0
			transport := &manifestFallbackTransport{
				direct: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					return response(http.StatusTooManyRequests, http.NoBody), nil
				}),
				proxies: []namedTransport{{name: "socks5://proxy:1080", transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					proxyCalls++
					return response(http.StatusOK, http.NoBody), nil
				})}},
				choose: func(int) int { return 0 },
			}

			req, err := http.NewRequest(tt.method, "https://registry-1.docker.io"+tt.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := transport.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}

			if resp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429", resp.StatusCode)
			}
			if proxyCalls != 0 {
				t.Fatalf("proxy calls = %d, want 0", proxyCalls)
			}
		})
	}
}

func TestManifestProxyFailureReturnsOriginal429(t *testing.T) {
	directBody := &closeRecorder{Reader: strings.NewReader("rate limited")}
	transport := &manifestFallbackTransport{
		direct: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return response(http.StatusTooManyRequests, directBody), nil
		}),
		proxies: []namedTransport{{name: "socks5://proxy:1080", transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, errors.New("proxy unavailable")
		})}},
		choose: func(int) int { return 0 },
	}

	req, err := http.NewRequest(http.MethodHead, "https://registry-1.docker.io/v2/library/node/manifests/latest", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", resp.StatusCode)
	}
	if directBody.closed {
		t.Fatal("original 429 response body was closed after proxy failed")
	}
}

func TestManifestProxyListBuildsSanitizedTransports(t *testing.T) {
	direct := http.DefaultTransport.(*http.Transport).Clone()
	transport, err := newManifestFallbackTransport(direct, "socks5://registry-user:very-secret@proxy-one:1080,\n socks5h://proxy-two:2080")
	if err != nil {
		t.Fatal(err)
	}

	if len(transport.proxies) != 2 {
		t.Fatalf("proxy count = %d, want 2", len(transport.proxies))
	}
	if transport.proxies[0].name != "socks5://proxy-one:1080" {
		t.Fatalf("first proxy name = %q, want sanitized host", transport.proxies[0].name)
	}
	if strings.Contains(transport.proxies[0].name, "registry-user") || strings.Contains(transport.proxies[0].name, "very-secret") {
		t.Fatalf("proxy name leaked credentials: %q", transport.proxies[0].name)
	}
}

func TestManifestProxyListRejectsUnsupportedScheme(t *testing.T) {
	direct := http.DefaultTransport.(*http.Transport).Clone()
	_, err := newManifestFallbackTransport(direct, "ftp://proxy.example:21")
	if err == nil {
		t.Fatal("unsupported proxy scheme was accepted")
	}
}

func TestManifest429FallbackIntegration(t *testing.T) {
	if os.Getenv("REGISTRY_MANIFEST_PROXY_INTEGRATION") != "1" {
		t.Skip("set REGISTRY_MANIFEST_PROXY_INTEGRATION=1 to use the configured proxy")
	}
	proxyList := os.Getenv(manifestProxiesEnv)
	if proxyList == "" {
		t.Fatalf("%s is required for integration testing", manifestProxiesEnv)
	}

	direct := http.DefaultTransport.(*http.Transport).Clone()
	transport, err := newManifestFallbackTransport(direct, proxyList)
	if err != nil {
		t.Fatal(err)
	}
	transport.direct = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return response(http.StatusTooManyRequests, http.NoBody), nil
	})

	req, err := http.NewRequest(http.MethodGet, "https://registry-1.docker.io/v2/library/busybox/manifests/latest", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 from Docker Hub through proxy", resp.StatusCode)
	}
}
