// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package client // import "miniflux.app/v2/client"

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
)

// RelatedEntries returns the entries from the authenticated user's
// subscriptions that are related to the given entry. The server ranks them
// with deterministic title/tag similarity, publication-time decay and a
// stable ID tiebreak. A non-positive limit uses the server default.
func (c *Client) RelatedEntries(entryID int64, limit int) (*EntryResultSet, error) {
	ctx, cancel := withDefaultTimeout()
	defer cancel()
	return c.RelatedEntriesContext(ctx, entryID, limit)
}

// RelatedEntriesContext is like RelatedEntries but accepts a context.
func (c *Client) RelatedEntriesContext(ctx context.Context, entryID int64, limit int) (*EntryResultSet, error) {
	path := fmt.Sprintf("/v1/entries/%d/related", entryID)
	if limit > 0 {
		path += "?limit=" + strconv.Itoa(limit)
	}

	body, err := c.request.Get(ctx, path)
	if err != nil {
		return nil, err
	}
	defer body.Close()

	var result EntryResultSet
	if err := json.NewDecoder(body).Decode(&result); err != nil {
		return nil, fmt.Errorf("miniflux: response error (%v)", err)
	}

	return &result, nil
}
