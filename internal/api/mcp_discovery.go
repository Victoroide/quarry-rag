package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/Victoroide/quarry-rag/internal/config"
)

// resourceMetadataPath is the well-known path of RFC 9728, section 3.
const resourceMetadataPath = "/.well-known/oauth-protected-resource"

// resourceMetadata tells a client where to get a token for the MCP endpoint
// (RFC 9728, section 2).
type resourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

// publishAuthorizationServer serves the metadata of the MCP endpoint on mux, for
// callers without credentials, and returns endpoint with the address of the
// metadata in its 401 answers. Both are fixed here, from the configuration alone:
// a request cannot change them, and answering one needs no other service.
func publishAuthorizationServer(mux *http.ServeMux, endpoint http.Handler, cfg *config.Config) (http.Handler, error) {
	resource, err := url.Parse(cfg.SubjectAuthority.Audience)
	if err != nil || resource.Scheme != "https" || resource.Host == "" || cfg.AuthzMode != config.AuthzModeGrants {
		return nil, errors.New("MCP authorization discovery needs grants mode and an HTTPS address as the audience")
	}
	document, err := json.Marshal(resourceMetadata{
		Resource:               cfg.SubjectAuthority.Audience,
		AuthorizationServers:   []string{cfg.SubjectAuthority.Issuer},
		BearerMethodsSupported: []string{"header"},
	})
	if err != nil {
		return nil, err
	}
	// The well-known path goes between the host and the path of the resource,
	// without a slash that is the whole path (RFC 9728, section 3.1).
	location := url.URL{Scheme: resource.Scheme, Host: resource.Host, Path: resourceMetadataPath}
	if resource.Path != "/" {
		location.Path += resource.Path
		location.RawPath = resourceMetadataPath + resource.EscapedPath()
	}
	serve := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != resourceMetadataPath && r.URL.Path != location.Path {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(document)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(document)
		}
	}
	mux.HandleFunc("GET "+resourceMetadataPath, serve)
	mux.HandleFunc("GET "+resourceMetadataPath+"/{resource...}", serve)
	// The address holds no quote or backslash, because String escapes them.
	challenge := `Bearer resource_metadata="` + location.String() + `"`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		endpoint.ServeHTTP(challengeWriter{w, challenge}, r)
	}), nil
}

// challengeWriter adds the challenge to a 401 answer and to no other.
type challengeWriter struct {
	http.ResponseWriter
	challenge string
}

func (w challengeWriter) WriteHeader(status int) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", w.challenge)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w challengeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
