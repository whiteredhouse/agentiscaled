package caller

import (
	"context"
	"errors"
	"io"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ServeUntilClosed runs server on client until the client closes its end,
// which is the normal way to stop and no error.
func ServeUntilClosed(ctx context.Context, server *mcp.Server, client mcp.Transport) error {
	if err := server.Run(ctx, client); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, mcp.ErrConnectionClosed) && ctx.Err() == nil {
		return err
	}
	return nil
}
