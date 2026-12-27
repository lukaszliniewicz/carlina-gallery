//go:build integration

package mcpbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/api"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// The whole way: an MCP client, the bridge, the API and the files of the previews.
func TestTheBridgeDeliversThePictureThatWasAskedFor(t *testing.T) {
	ctx := t.Context()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	const storeKey = "mcpbridge.previews"
	folder := t.TempDir()
	gallery := testsupport.NewGallery(t, pool, storeKey)
	photo := gallery.AddPhoto(t, testsupport.Original{ObjectKey: "originals/one", SHA256: strings.Repeat("a", 64), Bytes: 1, Width: 3000, Height: 2000})
	pictures := map[media.PreviewSize]string{
		media.PreviewMedium: plainJPEG(t, color.White), media.PreviewLarge: plainJPEG(t, color.Black),
	}
	for size, content := range pictures {
		var previewID string
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) (err error) {
			previewID, err = testsupport.InsertPreview(ctx, tx, photo.RevisionID, string(size), content)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		testsupport.WritePreviewFile(t, folder, previewID, content)
	}
	store, err := storage.NewLocalStore(storeKey, folder)
	if err != nil {
		t.Fatal(err)
	}
	browser, err := catalog.NewBrowserCatalog(pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := analysis.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	service, err := analysis.NewService(repository, browser)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := httptest.NewServer(api.New(api.Dependencies{Analysis: service}))
	t.Cleanup(endpoint.Close)

	for size, content := range pictures {
		t.Run(string(size), func(t *testing.T) {
			issued, err := repository.IssueAccess(ctx, gallery.UserID, analysis.AccessSpec{
				LibraryID: gallery.LibraryID, Destination: "test executor", Picture: size, ApproveExternal: true, AllowManaged: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			session := connectBridge(t, ctx, Connection{
				Version: connectionVersion, Endpoint: endpoint.URL, AccessID: issued.Context.AccessID, LibraryID: gallery.LibraryID,
				Token: issued.Token, ExpiresAt: issued.Context.ExpiresAt,
			})
			var run analysis.Run
			callTool(t, ctx, session, "create_run", analysis.CreateRunInput{
				RequestKey: "run", AssetIDs: []string{photo.AssetID}, Model: "test", Components: []analysis.Component{analysis.Caption},
			}, &run)
			var batch analysis.Batch
			callTool(t, ctx, session, "claim", analysis.ClaimInput{RunID: run.ID, RequestKey: "claim", WorkerID: "worker"}, &batch)
			if run.Picture != size || len(batch.Items) != 1 {
				t.Fatalf("run = %+v, batch = %+v", run, batch)
			}
			item := batch.Items[0]
			result := callTool(t, ctx, session, "input", analysis.InputRequest{
				RunID: run.ID, BatchID: batch.ID, ItemID: item.ID, LeaseToken: item.LeaseToken, InputSHA256: item.InputSHA256,
			}, nil)
			for _, part := range result.Content {
				if picture, ok := part.(*mcp.ImageContent); ok && string(picture.Data) == content {
					return
				}
			}
			t.Fatal("the bridge delivered another picture")
		})
	}
}

func connectBridge(t *testing.T, ctx context.Context, connection Connection) *mcp.ClientSession {
	t.Helper()
	client, err := NewClient(connection)
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(client, "test")
	if err != nil {
		t.Fatal(err)
	}
	clientSide, serverSide := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverSide, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callTool(t *testing.T, ctx context.Context, session *mcp.ClientSession, name string, input, output any) *mcp.CallToolResult {
	t.Helper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "gallery_analysis_" + name, Arguments: input})
	if err != nil || result.IsError {
		t.Fatalf("%s = %+v, %v", name, result, err)
	}
	if output != nil {
		encoded, err := json.Marshal(result.StructuredContent)
		if err != nil || json.Unmarshal(encoded, output) != nil {
			t.Fatalf("%s returned %v", name, result.StructuredContent)
		}
	}
	return result
}

func plainJPEG(t *testing.T, shade color.Color) string {
	t.Helper()
	picture := image.NewGray(image.Rect(0, 0, 768, 512))
	draw.Draw(picture, picture.Bounds(), image.NewUniform(shade), image.Point{}, draw.Src)
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, picture, nil); err != nil {
		t.Fatal(err)
	}
	return encoded.String()
}
