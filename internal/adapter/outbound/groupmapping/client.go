// Package groupmapping implements port.GroupMappingClient — the outbound HTTP
// call to the Group Mapping service's GM-REF-1 reference API, used by RP-20
// to verify that no active role mappings depend on a group before it is
// deleted (deletion-protection protocol, hand-off §4).
//
// Fail closed: any non-200 response or transport error causes RP-20 to abort
// with ErrGroupMappingUnavailable, never to silently delete a mapped group.
package groupmapping

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/adapter/outbound/httpx"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/iam-realm-provisioner/internal/core/port"
)

// referencesResponse is the wire shape of GM-REF-1's response body.
type referencesResponse struct {
	GroupName          string `json:"group_name"`
	Referenced         bool   `json:"referenced"`
	ActiveMappingCount int    `json:"activeMappingCount"`
}

// Client implements port.GroupMappingClient.
type Client struct {
	baseURL string
	http    *http.Client
	log     port.Logger
}

var _ port.GroupMappingClient = (*Client)(nil)

// New constructs a Client that calls Group Mapping at baseURL.
// baseURL is the service's mesh-internal base, e.g.
// "http://iam-group-mapping.iam.svc.cluster.local:8080".
func New(baseURL string, log port.Logger) *Client {
	return &Client{
		baseURL: baseURL,
		http:    httpx.NewClient(5 * time.Second),
		log:     log,
	}
}

// GetGroupMappingReferences calls GM-REF-1
// (GET /internal/v1/tenants/:id/group-mappings/references?group_name=<n>)
// and returns whether any active role mappings reference the named group.
//
// Fail closed (hand-off §GD-05): any non-200 response or network error
// returns ErrGroupMappingUnavailable so RP-20 aborts rather than silently
// deleting a potentially mapped group.
func (c *Client) GetGroupMappingReferences(ctx context.Context, tenantID uuid.UUID, groupName string) (*port.GroupMappingReferences, error) {
	endpoint := fmt.Sprintf("%s/internal/v1/tenants/%s/group-mappings/references",
		c.baseURL, tenantID.String())
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, domain.NewError(domain.ErrGroupMappingUnavailable, "group mapping: invalid base URL").
			WithDetails(map[string]any{"error": err.Error()})
	}
	q := u.Query()
	q.Set("group_name", groupName)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, domain.NewError(domain.ErrGroupMappingUnavailable, "group mapping: build request failed").
			WithDetails(map[string]any{"error": err.Error()})
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req) //nolint:bodyclose // closed via httpx.CloseBody
	if err != nil {
		return nil, domain.NewError(domain.ErrGroupMappingUnavailable, "group mapping: request failed").
			WithDetails(map[string]any{"error": err.Error()})
	}
	defer httpx.CloseBody(c.log, resp.Body)

	if resp.StatusCode != http.StatusOK {
		return nil, domain.NewError(domain.ErrGroupMappingUnavailable,
			fmt.Sprintf("group mapping: unexpected status %d from GM-REF-1", resp.StatusCode)).
			WithDetails(map[string]any{"status": resp.StatusCode})
	}

	var body referencesResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, domain.NewError(domain.ErrGroupMappingUnavailable, "group mapping: decode response failed").
			WithDetails(map[string]any{"error": err.Error()})
	}

	return &port.GroupMappingReferences{
		GroupName:          body.GroupName,
		Referenced:         body.Referenced,
		ActiveMappingCount: body.ActiveMappingCount,
	}, nil
}
