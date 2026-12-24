package osbclient

import (
	"context"
	"net/url"
)

func vaultPath(id string) string {
	return "/sandboxes/" + url.PathEscape(id) + "/egress/credential-vault"
}

// CreateCredentialVault loads a sandbox's vault. req is the OpenSandbox vault body; its values
// are write-only, and the server keeps them in memory.
func (c *Client) CreateCredentialVault(ctx context.Context, id string, req any) error {
	_, err := c.requester().do(ctx, "POST", vaultPath(id), nil, req, nil)

	return err
}

// CheckCredentialVault reports whether the sandbox's vault is still loaded.
func (c *Client) CheckCredentialVault(ctx context.Context, id string) error {
	_, err := c.requester().do(ctx, "GET", vaultPath(id), nil, nil, nil)

	return err
}
