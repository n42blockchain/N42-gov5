package sync

import (
	"context"
	"testing"

	fastssz "github.com/prysmaticlabs/fastssz"

	"github.com/n42blockchain/N42/proto/sync_pb"
)

// syncTWriteSuccess writes a success response code followed by the SSZ
// encoding of msg to the stream, mirroring what a real RPC handler does.
func syncTWriteSuccess(t *testing.T, fp *fakeP2P, stream *fakeStream, msg fastssz.Marshaler) {
	t.Helper()
	if _, err := stream.Write([]byte{responseCodeSuccess}); err != nil {
		t.Fatalf("write success code: %v", err)
	}
	if _, err := fp.Encoding().EncodeWithMaxLength(stream, msg); err != nil {
		t.Fatalf("encode response: %v", err)
	}
}

func TestSendBlobSidecarsByRangeSuccess(t *testing.T) {
	fp, server := syncTNewSendRequestFixture(t)
	resp := &sync_pb.BlobSidecarsResponse{}
	go func() {
		defer server.Close()
		syncTWriteSuccess(t, fp, server, resp)
	}()
	got, err := SendBlobSidecarsByRange(context.Background(), fp, fp.self, &sync_pb.BlobSidecarsByRangeRequest{})
	if err != nil {
		t.Fatalf("SendBlobSidecarsByRange: %v", err)
	}
	if got == nil {
		t.Fatal("expected a non-nil response")
	}
}

func TestSendBlobSidecarsByRangeErrorCode(t *testing.T) {
	fp, server := syncTNewSendRequestFixture(t)
	go func() {
		defer server.Close()
		writeErrorResponseToStream(responseCodeServerError, "nope", server, fp)
	}()
	_, err := SendBlobSidecarsByRange(context.Background(), fp, fp.self, &sync_pb.BlobSidecarsByRangeRequest{})
	if err == nil {
		t.Fatal("expected an error for a server-error response code")
	}
}

func TestSendBlobSidecarsByRangeSendError(t *testing.T) {
	fp := newFakeP2P(t)
	fp.sendErr = errBoom
	_, err := SendBlobSidecarsByRange(context.Background(), fp, fp.self, &sync_pb.BlobSidecarsByRangeRequest{})
	if err == nil {
		t.Fatal("expected error when Send fails")
	}
}

func TestSendBlobSidecarsByRootSuccess(t *testing.T) {
	fp, server := syncTNewSendRequestFixture(t)
	resp := &sync_pb.BlobSidecarsResponse{}
	go func() {
		defer server.Close()
		syncTWriteSuccess(t, fp, server, resp)
	}()
	got, err := SendBlobSidecarsByRoot(context.Background(), fp, fp.self, &sync_pb.BlobSidecarsByRootRequest{})
	if err != nil {
		t.Fatalf("SendBlobSidecarsByRoot: %v", err)
	}
	if got == nil {
		t.Fatal("expected a non-nil response")
	}
}

func TestSendBlobSidecarsByRootErrorCode(t *testing.T) {
	fp, server := syncTNewSendRequestFixture(t)
	go func() {
		defer server.Close()
		writeErrorResponseToStream(responseCodeInvalidRequest, "bad", server, fp)
	}()
	_, err := SendBlobSidecarsByRoot(context.Background(), fp, fp.self, &sync_pb.BlobSidecarsByRootRequest{})
	if err == nil {
		t.Fatal("expected an error for an invalid-request response code")
	}
}
