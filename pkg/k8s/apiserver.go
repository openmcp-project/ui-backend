package k8s

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"

	"github.com/patrickmn/go-cache"
	"k8s.io/api/apidiscovery/v2beta1"
)

// maxCacheableResponseBytes caps the size of a response body that the response
// cache will store. Larger responses are served through but not cached to keep
// the cache from growing unbounded.
const maxCacheableResponseBytes = 1 << 20 // 1MiB

// requestTimeout bounds how long a single api server request may take, so a hung
// api server cannot pin a connection (and its goroutine) forever.
const requestTimeout = 30 * time.Second

// maxTransportCacheEntries bounds the number of cached transports. When the
// limit is exceeded an arbitrary entry is evicted and its idle connections are
// closed so eviction does not re-leak connection pools.
const maxTransportCacheEntries = 128

// transportCache is a bounded, concurrency-safe cache of *http.Transport keyed
// by a hash of the TLS-affecting inputs. Reusing transports recovers connection
// pooling and keep-alives that would otherwise leak on every request.
type transportCache struct {
	mu      sync.Mutex
	entries map[string]*http.Transport
	limit   int
}

func newTransportCache(limit int) *transportCache {
	return &transportCache{
		entries: make(map[string]*http.Transport),
		limit:   limit,
	}
}

// getOrCreate returns the cached transport for key, or builds one with build and
// stores it. When the cache is full an existing entry is evicted and its idle
// connections are closed.
func (c *transportCache) getOrCreate(key string, build func() *http.Transport) *http.Transport {
	c.mu.Lock()
	defer c.mu.Unlock()

	if t, ok := c.entries[key]; ok {
		return t
	}

	if len(c.entries) >= c.limit {
		for k, evicted := range c.entries {
			delete(c.entries, k)
			evicted.CloseIdleConnections()
			break
		}
	}

	t := build()
	c.entries[key] = t
	return t
}

var sharedTransportCache = newTransportCache(maxTransportCacheEntries)

func RequestApiServer(kube Kube, request Request, config KubeConfig, result interface{}) error {
	if request.Headers == nil {
		request.Headers = make(map[string][]string)
	}
	request.Headers["Content-Type"] = []string{"application/json"}

	res, err := kube.RequestApiServerRaw(request, config)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}

	if err := json.Unmarshal(body, result); err != nil {
		return fmt.Errorf("failed to decode json response: %v", err)
	}

	return nil
}

type Request struct {
	Method  string
	Path    string
	Query   map[string][]string
	Headers map[string][]string
	Body    io.Reader
}

type Kube interface {
	RequestApiServerRaw(request Request, config KubeConfig) (*http.Response, error)
	RequestApiGroupsByCategory(config KubeConfig, category string) ([]v2beta1.APIGroupDiscovery, error)
}

var _ Kube = HttpKube{}

type HttpKube struct{}

// RequestApiServerRaw It is expected that the config of type Kubeconfig is valid, meaning the arrays .clusters and .users are not empty
func (HttpKube) RequestApiServerRaw(request Request, config KubeConfig) (*http.Response, error) {
	tlsConfig := tls.Config{}
	if len(config.Clusters) == 0 || len(config.Users) == 0 {
		return nil, fmt.Errorf("invalid kubeconfig: empty clusters or users")
	}
	cluster := config.Clusters[0]
	user := config.Users[0]

	if cluster.Cluster.CertificateAuthorityData != "" {
		caCertBytes, err := base64.StdEncoding.DecodeString(cluster.Cluster.CertificateAuthorityData)
		if err != nil {
			return nil, fmt.Errorf("failed to decode CA certificate data: %v", err)
		}

		caCertPool := x509.NewCertPool()
		if !caCertPool.AppendCertsFromPEM(caCertBytes) {
			return nil, fmt.Errorf("failed to append CA certificate")
		}

		tlsConfig.RootCAs = caCertPool
	}

	if user.User.ClientCertificateData != "" {
		clientCertBytes, err := base64.StdEncoding.DecodeString(user.User.ClientCertificateData)
		if err != nil {
			return nil, fmt.Errorf("failed to decode client certificate data: %v", err)
		}

		clientKeyBytes, err := base64.StdEncoding.DecodeString(user.User.ClientKeyData)
		if err != nil {
			return nil, fmt.Errorf("failed to decode client key data: %v", err)
		}

		clientCert, err := tls.X509KeyPair(clientCertBytes, clientKeyBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to load client key pair: %v", err)
		}

		tlsConfig.Certificates = []tls.Certificate{clientCert}
	}

	requestUrlStr, err := url.JoinPath(cluster.Cluster.Server, request.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to join url path: %v", err)
	}

	requestUrl, err := url.Parse(requestUrlStr)
	if err != nil {
		return nil, fmt.Errorf("failed to parse url: %v", err)
	}

	requestUrl.RawQuery = url.Values(request.Query).Encode()

	req, err := http.NewRequest(request.Method, requestUrl.String(), request.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %v", err)
	}

	if request.Headers != nil {
		for k, v := range request.Headers {
			for _, vv := range v {
				req.Header.Add(k, vv)
			}
		}
	}
	// Browser session cookies must never reach a Kubernetes API server.
	req.Header.Del("Cookie")

	if user.User.Token != "" {
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", user.User.Token))
	}

	// Build a cache key from all TLS-affecting inputs. The bearer token is
	// deliberately excluded: it is a per-request header, not transport-level
	// material. sha256 is used (not fnv) because a collision here would serve a
	// transport built for a different cluster - a security issue.
	keyHash := sha256.New()
	keyHash.Write([]byte(cluster.Cluster.Server))
	keyHash.Write([]byte{0})
	keyHash.Write([]byte(cluster.Cluster.CertificateAuthorityData))
	keyHash.Write([]byte{0})
	keyHash.Write([]byte(user.User.ClientCertificateData))
	keyHash.Write([]byte{0})
	keyHash.Write([]byte(user.User.ClientKeyData))
	transportKey := hex.EncodeToString(keyHash.Sum(nil))

	transport := sharedTransportCache.getOrCreate(transportKey, func() *http.Transport {
		return &http.Transport{
			TLSClientConfig:     &tlsConfig,
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     90 * time.Second,
			ForceAttemptHTTP2:   true,
		}
	})

	client := &http.Client{
		Transport: transport,
		Timeout:   requestTimeout,
	}

	slog.Debug("requesting api server", "method", request.Method, "host", config.Clusters[0].Cluster.Server, "path", request.Path)
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to request api server: %v", err)
	}

	return res, nil
}

func (h HttpKube) RequestApiGroupsByCategory(config KubeConfig, category string) ([]v2beta1.APIGroupDiscovery, error) {
	acceptHeader := "application/json;g=apidiscovery.k8s.io;v=v2;as=APIGroupDiscoveryList,application/json;g=apidiscovery.k8s.io;v=v2beta1;as=APIGroupDiscoveryList,application/json"
	req := Request{
		Method: "GET",
		Path:   "/api",
		Headers: map[string][]string{
			"Accept": {acceptHeader},
		},
	}

	var apiGroups v2beta1.APIGroupDiscoveryList
	if err := RequestApiServer(h, req, config, &apiGroups); err != nil {
		return nil, err
	}

	req = Request{
		Method: "GET",
		Path:   "/apis",
		Headers: map[string][]string{
			"Accept": {acceptHeader},
		},
	}

	var apisGroups v2beta1.APIGroupDiscoveryList
	if err := RequestApiServer(h, req, config, &apiGroups); err != nil {
		return nil, err
	}

	apiGroupItems := append(apiGroups.Items, apisGroups.Items...)

	var filteredItems []v2beta1.APIGroupDiscovery
	for _, item := range apiGroupItems {
		filteredVersions := []v2beta1.APIVersionDiscovery{}
		for _, version := range item.Versions {
			filteredVersion := version
			filteredResources := []v2beta1.APIResourceDiscovery{}
			for _, resource := range version.Resources {
				if resource.Categories != nil {
					for _, cat := range resource.Categories {
						if cat == category {
							filteredResources = append(filteredResources, resource)
						}
					}
				}
			}

			if len(filteredResources) > 0 {
				filteredVersion.Resources = filteredResources
				filteredVersions = append(filteredVersions, filteredVersion)
			}
		}

		if len(filteredVersions) > 0 {
			item.Versions = filteredVersions
			filteredItems = append(filteredItems, item)
		}
	}

	return filteredItems, nil
}

var _ Kube = cachingKube{}

type cachingKube struct {
	downstream Kube
	cache      *cache.Cache
}

func NewCachingKube(downstream Kube, defaultExpiration, cleanupInterval time.Duration) Kube {
	kube := cachingKube{
		downstream: downstream,
		cache:      cache.New(defaultExpiration, cleanupInterval),
	}
	return &kube
}

func (c cachingKube) RequestApiServerRaw(request Request, config KubeConfig) (*http.Response, error) {
	// this key is a unique identifier for the request - however, it is not guaranteed to be unique
	key := fmt.Sprintf("%s %s %s %s %s %v", request.Method, request.Path, request.Body, request.Headers, request.Query, config)

	h := fnv.New128()
	_, err := h.Write([]byte(key))
	if err != nil {
		return nil, err
	}
	hashedKey := string(h.Sum(nil))

	if res, found := c.cache.Get(hashedKey); found {
		if err, ok := res.(*error); ok {
			return nil, *err
		}

		respAsBytes := res.(*[]byte)
		r := bufio.NewReader(bytes.NewReader(*respAsBytes))
		slog.Debug("return cached result", "method", request.Method, "host", config.Clusters[0].Cluster.Server, "path", request.Path)
		return http.ReadResponse(r, nil)
	}

	res, err := c.downstream.RequestApiServerRaw(request, config)
	if err != nil {
		c.cache.Set(hashedKey, &err, cache.DefaultExpiration)
		return nil, err
	}
	response, err := httputil.DumpResponse(res, true)
	if err != nil {
		// DumpResponse consumed/failed on res.Body; the caller receives an error
		// and will never close it, so close it here to avoid leaking it.
		res.Body.Close()
		return nil, err
	}
	// Only cache responses up to a bounded size so the cache cannot grow
	// unbounded with large bodies (it is otherwise TTL-eviction only).
	if len(response) <= maxCacheableResponseBytes {
		c.cache.Set(hashedKey, &response, cache.DefaultExpiration)
	}
	return res, nil
}

func (c cachingKube) RequestApiGroupsByCategory(config KubeConfig, category string) ([]v2beta1.APIGroupDiscovery, error) {
	key := fmt.Sprintf("resources %v %s", config, category)
	if res, found := c.cache.Get(key); found {
		if err, ok := res.(*error); ok {
			return nil, *err
		}

		return res.([]v2beta1.APIGroupDiscovery), nil
	}

	res, err := c.downstream.RequestApiGroupsByCategory(config, category)
	if err != nil {
		c.cache.Set(key, &err, cache.DefaultExpiration)
		return nil, err
	}
	c.cache.Set(key, res, cache.DefaultExpiration)
	return res, nil
}
