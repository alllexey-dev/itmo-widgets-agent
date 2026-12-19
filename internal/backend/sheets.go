package backend

import (
	"context"
	"errors"
	"net/http"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

// WatchSheets reads the entire current plan for this connection. The owner
// comes from the agent's own session, never from a field in this response.
func (c *Client) WatchSheets(ctx context.Context) ([]watch.SheetPlan, error) {
	var data []struct {
		SheetID string `json:"sheetId"`
		Cells   []struct {
			GID        *int64 `json:"gid"`
			Column     *int   `json:"column"`
			HeaderHash string `json:"headerHash"`
		} `json:"cells"`
	}
	if err := c.watchRequest(ctx, http.MethodGet, "/api/client/sheets", nil, &data); err != nil {
		return nil, err
	}
	if data == nil {
		return nil, errors.New("missing sheet plans")
	}
	plans := make([]watch.SheetPlan, len(data))
	for i, sheet := range data {
		plans[i].SheetID = sheet.SheetID
		for _, cell := range sheet.Cells {
			// Zero is valid for both fields. An absent field is not zero.
			if cell.GID == nil || cell.Column == nil {
				return nil, errors.New("missing sheet selector")
			}
			plans[i].Cells = append(plans[i].Cells, watch.SheetCell{
				GID: *cell.GID, Column: *cell.Column, HeaderHash: cell.HeaderHash,
			})
		}
	}
	if err := watch.ValidateSheetPlans(plans); err != nil {
		return nil, err
	}
	return plans, nil
}
