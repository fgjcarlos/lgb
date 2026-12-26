// discovery.go — the endpoints as the client reaches them.
package opcua

import (
	"net/url"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"
)

// getEndpoints answers with the URL the client asked for. gopcua only lists the
// endpoints whose URL is the configured one, which no client can send when the
// server listens on 0.0.0.0 or behind a published container port.
func (g *gate) getEndpoints(_ *uasc.SecureChannel, r ua.Request, _ uint32) (ua.Response, error) {
	req, ok := r.(*ua.GetEndpointsRequest)
	if !ok {
		return nil, ua.StatusBadRequestTypeInvalid
	}
	return &ua.GetEndpointsResponse{
		ResponseHeader: responseHeader(req.RequestHeader.RequestHandle, ua.StatusOK),
		Endpoints:      g.endpointsAt(req.EndpointURL),
	}, nil
}

// endpointsAt returns the server's endpoints at clientURL, or at the configured
// URL when clientURL is not one.
func (g *gate) endpointsAt(clientURL string) []*ua.EndpointDescription {
	endpoints := g.srv.Endpoints()
	if u, err := url.Parse(clientURL); err != nil || u.Scheme != "opc.tcp" || u.Host == "" {
		return endpoints
	}
	for i, ep := range endpoints {
		at := *ep
		at.EndpointURL = clientURL
		if ep.Server != nil {
			server := *ep.Server
			server.DiscoveryURLs = []string{clientURL}
			at.Server = &server
		}
		endpoints[i] = &at
	}
	return endpoints
}
