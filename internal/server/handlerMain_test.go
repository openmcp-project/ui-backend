package server

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openmcp-project/ui-backend/pkg/k8s"
)

func TestExtractRequestDataHeadersAreIndependent(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces", nil)
	req.Header.Set("Authorization", "synthetic-crate-token")
	req.Header.Add("Cookie", "__Host-session=synthetic")
	req.Header.Add("Cookie", "session=synthetic")
	req.Header.Set("Accept", "application/json")
	original := req.Header.Clone()

	data, err := extractRequestData(req)
	if err != nil {
		t.Fatal(err)
	}
	DeleteMultiple(data.Headers, prohibitedRequestHeaders)
	if !reflect.DeepEqual(req.Header, original) {
		t.Error("filtering outbound headers changed the incoming request")
	}
	if len(data.Headers["Cookie"]) != 0 || len(data.Headers["Authorization"]) != 0 || !reflect.DeepEqual(data.Headers["Accept"], original["Accept"]) {
		t.Error("outbound header filtering changed")
	}
}

func TestKubernetesCookieBoundary(t *testing.T) {
	const crateToken = "synthetic-crate-token"
	const mcpToken = "synthetic-mcp-token"
	const patchResponse = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"example","resourceVersion":"74"}}`
	const watchResponse = "{\"type\":\"ADDED\",\"object\":{\"apiVersion\":\"v1\",\"kind\":\"ConfigMap\",\"metadata\":{\"name\":\"example\",\"resourceVersion\":\"74\"}}}\n" +
		"{\"type\":\"MODIFIED\",\"object\":{\"apiVersion\":\"v1\",\"kind\":\"ConfigMap\",\"metadata\":{\"name\":\"example\",\"resourceVersion\":\"75\"}}}\n" +
		"{\"type\":\"BOOKMARK\",\"object\":{\"metadata\":{\"resourceVersion\":\"76\"}}}\n"

	type receivedRequest struct {
		method string
		path   string
		query  url.Values
		header http.Header
		body   string
	}
	received := make(chan receivedRequest, 64)
	var mcpV1Kubeconfig, mcpV2Kubeconfig string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream request body: %v", err)
			http.Error(w, "read failed", http.StatusBadRequest)
			return
		}
		received <- receivedRequest{r.Method, r.URL.Path, r.URL.Query(), r.Header.Clone(), string(body)}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/crate/apis/core.openmcp.cloud/v1alpha1/namespaces/project-test--ws-test/managedcontrolplanes/test":
			_, _ = io.WriteString(w, `{"status":{"components":{"authentication":{"access":{"namespace":"fixture","name":"mcp","key":"kubeconfig"}}}}}`)
		case "/crate/apis/core.open-control-plane.io/v2alpha1/namespaces/project-test--ws-test/controlplanes/test":
			_, _ = io.WriteString(w, `{"status":{"access":{"oidc_openmcp":{"name":"mcp"}}}}`)
		case "/crate/api/v1/namespaces/fixture/secrets/mcp":
			_ = json.NewEncoder(w).Encode(k8s.Secret{Data: map[string][]byte{"kubeconfig": []byte(mcpV1Kubeconfig)}})
		case "/crate/api/v1/namespaces/project-test--ws-test/secrets/mcp":
			_ = json.NewEncoder(w).Encode(k8s.Secret{Data: map[string][]byte{"kubeconfig": []byte(mcpV2Kubeconfig)}})
		default:
			w.Header().Set("X-Kubernetes-Fixture", "loopback")
			if r.URL.Query().Get("watch") == "true" {
				w.Header().Set("Content-Type", "application/json;stream=watch")
				for _, event := range strings.SplitAfter(watchResponse, "\n") {
					_, _ = io.WriteString(w, event)
					w.(http.Flusher).Flush()
				}
				return
			}
			_, _ = io.WriteString(w, patchResponse)
		}
	}))
	t.Cleanup(upstream.Close)
	ca := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw}))
	kubeconfig := func(prefix string) string {
		return fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: fixture\n  cluster:\n    server: %s/%s\n    certificate-authority-data: %s\nusers:\n- name: fixture\n  user:\n    token: unused-fixture-token\n", upstream.URL, prefix, ca)
	}
	mcpV1Kubeconfig = kubeconfig("mcp/v1")
	mcpV2Kubeconfig = kubeconfig("mcp/v2")
	crateConfig, err := k8s.ParseKubeconfig(kubeconfig("crate"))
	if err != nil {
		t.Fatal(err)
	}

	middleware := newMiddleware(&shared{
		crateKube:      k8s.NewCachingKube(k8s.HttpKube{}, 30*time.Second, time.Minute),
		downstreamKube: k8s.HttpKube{},
		getCrateKubeconfig: func() (k8s.KubeConfig, bool) {
			config := crateConfig
			config.Users = append([]k8s.UserListEntry(nil), config.Users...)
			return config, true
		},
	})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		original := r.Header.Clone()
		middleware.ServeHTTP(w, r)
		if !reflect.DeepEqual(r.Header, original) {
			t.Error("proxy changed the incoming request headers")
		}
	}))
	t.Cleanup(backend.Close)
	client := backend.Client()
	client.Timeout = 5 * time.Second
	patchQuery := url.Values{"fieldManager": {"headlamp"}, "dryRun": {"All"}, "fieldValidation": {"Strict"}}
	requests := []struct {
		name, method, path, body, accept, contentType string
		query                                         url.Values
		response, responseContentType                 string
	}{
		{"json-patch", http.MethodPatch, "/api/v1/namespaces/default/configmaps/example", `[{"op":"add","path":"/data","value":{"key":"value"}}]`, "application/json;as=Table;g=meta.k8s.io;v=v1,application/json", "application/json-patch+json", patchQuery, patchResponse, "application/json"},
		{"merge-patch", http.MethodPatch, "/api/v1/namespaces/default/configmaps/example", `{"data":{"key":"value"}}`, "application/json", "application/merge-patch+json", patchQuery, patchResponse, "application/json"},
		{"strategic-merge-patch", http.MethodPatch, "/api/v1/namespaces/default/configmaps/example", `{"data":{"key":"value"}}`, "application/json", "application/strategic-merge-patch+json", patchQuery, patchResponse, "application/json"},
		{"apply-patch", http.MethodPatch, "/api/v1/namespaces/default/configmaps/example", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\ndata:\n  key: value\n", "application/json", "application/apply-patch+yaml", url.Values{"fieldManager": {"headlamp"}, "force": {"true"}}, patchResponse, "application/json"},
		{"watch", http.MethodGet, "/api/v1/namespaces/default/configmaps", "", "application/json", "", url.Values{"watch": {"true"}, "allowWatchBookmarks": {"true"}, "resourceVersion": {"73"}, "labelSelector": {"app=example,tier in (ui,api)"}, "fieldSelector": {"metadata.name=example"}, "timeoutSeconds": {"1"}}, watchResponse, "application/json;stream=watch"},
	}
	targets := []struct {
		name, prefix, token string
		headers             http.Header
	}{
		{"crate", "/crate", crateToken, http.Header{"X-Use-Crate": {"true"}}},
		{"mcp-v1", "/mcp/v1", mcpToken, http.Header{"X-Project": {"test"}, "X-Workspace": {"test"}, "X-Mcp": {"test"}}},
		{"mcp-v2", "/mcp/v2", mcpToken, http.Header{"X-Project": {"test"}, "X-Workspace": {"test"}, "X-Mcp": {"test"}, "X-Mcp-Version": {"v2"}}},
	}
	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			for _, tc := range requests {
				t.Run(tc.name, func(t *testing.T) {
					req, err := http.NewRequest(tc.method, backend.URL+tc.path+"?"+tc.query.Encode(), strings.NewReader(tc.body))
					if err != nil {
						t.Fatal(err)
					}
					req.Header = target.headers.Clone()
					req.Header.Set("Authorization", crateToken+","+mcpToken)
					req.Header.Add("Cookie", "__Host-session=synthetic; __Host-session-encryption-key=synthetic")
					req.Header.Add("Cookie", "session=synthetic; session-encryption-key=synthetic; unrelated=synthetic")
					req.Header.Set("Accept", tc.accept)
					if tc.contentType != "" {
						req.Header.Set("Content-Type", tc.contentType)
					}
					resp, err := client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					body, err := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if err != nil {
						t.Fatal(err)
					}
					if resp.StatusCode != http.StatusOK || string(body) != tc.response || resp.Header.Get("Content-Type") != tc.responseContentType || resp.Header.Get("X-Kubernetes-Fixture") != "loopback" {
						t.Errorf("upstream response changed: status=%d content-type=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
					}

					found := false
					for len(received) > 0 {
						got := <-received
						expectedToken := crateToken
						if strings.HasPrefix(got.path, "/mcp/") {
							expectedToken = mcpToken
						}
						cookieNames := make([]string, 0)
						for _, cookie := range (&http.Request{Header: got.header}).Cookies() {
							cookieNames = append(cookieNames, cookie.Name)
						}
						cookiePresent := len(got.header.Values("Cookie")) != 0
						authMatches := reflect.DeepEqual(got.header.Values("Authorization"), []string{"Bearer " + expectedToken})
						t.Logf("upstream method=%s path=%s cookie_present=%t cookie_names=%v authorization_matches=%t", got.method, got.path, cookiePresent, cookieNames, authMatches)
						if cookiePresent || !authMatches {
							t.Errorf("Kubernetes header boundary failed: cookie_present=%t authorization_matches=%t", cookiePresent, authMatches)
						}
						if got.path != target.prefix+tc.path {
							continue
						}
						found = true
						if got.method != tc.method || !reflect.DeepEqual(got.query, tc.query) || got.body != tc.body || got.header.Get("Accept") != tc.accept || got.header.Get("Content-Type") != tc.contentType || expectedToken != target.token {
							t.Errorf("request semantics changed: method=%s path=%s query=%v accept=%q content-type=%q body=%q", got.method, got.path, got.query, got.header.Get("Accept"), got.header.Get("Content-Type"), got.body)
						}
					}
					if !found {
						t.Error("selected Kubernetes upstream was not reached")
					}
				})
			}
		})
	}
}
