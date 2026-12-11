package k8s

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestRequestApiServerRawDropsCookies(t *testing.T) {
	const token = "synthetic-selected-token"
	received := make(chan http.Header, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)
	config, err := ParseKubeconfig(fmt.Sprintf("clusters:\n- cluster:\n    server: %s\nusers:\n- user:\n    token: %s\n", upstream.URL, token))
	if err != nil {
		t.Fatal(err)
	}
	headers := http.Header{
		"Cookie":        {"__Host-session=synthetic", "__Host-session-encryption-key=synthetic"},
		"cookie":        {"session=synthetic"},
		"cOoKiE":        {"session-encryption-key=synthetic"},
		"Authorization": {"synthetic-incoming-authorization"},
		"Accept":        {"application/json"},
	}
	before := headers.Clone()
	res, err := (HttpKube{}).RequestApiServerRaw(Request{Method: http.MethodGet, Path: "/api/v1/namespaces", Headers: headers}, config)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	got := <-received
	cookiePresent := len(got.Values("Cookie")) != 0
	authMatches := reflect.DeepEqual(got.Values("Authorization"), []string{"Bearer " + token})
	t.Logf("upstream cookie_present=%t authorization_matches=%t", cookiePresent, authMatches)
	if cookiePresent || !authMatches {
		t.Errorf("Kubernetes header boundary failed: cookie_present=%t authorization_matches=%t", cookiePresent, authMatches)
	}
	if got.Get("Accept") != "application/json" || !reflect.DeepEqual(headers, before) {
		t.Error("transport changed the caller's headers or the upstream Accept header")
	}
}
