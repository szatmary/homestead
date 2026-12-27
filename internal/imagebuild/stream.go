package imagebuild

import (
	"context"
	"errors"
	"fmt"
	"io"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// A build passes between machines as ImagesService.Build and
// PeerService.BuildImage carry it, in the same messages: from the command
// line to any node, on to the leader, and on to the node that builds.
// Serve and Call are the two ends of such a call.

// chunk is the most bytes of the folder in one message.
const chunk = 64 << 10

// serverStream is the serving end of a call.
type serverStream interface {
	Receive() (*pb.ImagesServiceBuildRequest, error)
	Send(*pb.ImagesServiceBuildResponse) error
}

// Serve serves the call of stream, whose context is ctx, with build: req is
// the image it names, src the folder's tar archive as it comes, and log
// takes the output. Its error ends the call. The build's context ends with
// ctx, and as the folder's archive is cut off, whose error is then the
// call's; a Read of src, and the next Write to log, then fail.
func Serve(ctx context.Context, stream serverStream, build func(ctx context.Context, req Request, src io.ReadCloser, log io.Writer) (digest string, err error)) error {
	first, err := stream.Receive()
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	image := first.GetImage()
	if image == nil {
		return connect.NewError(connect.CodeInvalidArgument, "the first request names no image")
	}
	src, folder := io.Pipe()
	ctx, cutOff := context.WithCancelCause(ctx)
	defer cutOff(nil)
	context.AfterFunc(ctx, func() { folder.CloseWithError(ctx.Err()) })
	// A Receive under way heeds no context: the stream's end, as Serve
	// returns, ends it.
	go receiveFolder(stream, folder, cutOff)
	req := Request{Repository: image.GetRepository(), Tag: image.GetTag(), Platform: image.GetPlatform()}
	digest, err := build(ctx, req, src, &outputStream{ctx: ctx, stream: stream})
	if err != nil {
		if cut, ok := errors.AsType[*connect.Error](context.Cause(ctx)); ok {
			return cut
		}
		return err
	}
	return stream.Send(&pb.ImagesServiceBuildResponse{Part: &pb.ImagesServiceBuildResponse_Digest{Digest: digest}})
}

// receiveFolder writes the folder that stream's requests hold to w, and
// closes w at its end, or calls cutOff with why the folder ended before it.
// It returns too once w's reader is closed.
func receiveFolder(stream serverStream, w *io.PipeWriter, cutOff context.CancelCauseFunc) {
	for {
		req, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			w.Close()
			return
		}
		if err == nil && req.GetImage() != nil {
			err = connect.NewError(connect.CodeInvalidArgument, "a request after the first names an image")
		}
		if err != nil {
			cutOff(err)
			return
		}
		if _, err := w.Write(req.GetTar()); err != nil {
			return
		}
	}
}

// outputStream sends what is written to it as a call's output, until ctx
// ends.
type outputStream struct {
	ctx    context.Context
	stream serverStream
}

func (o *outputStream) Write(p []byte) (int, error) {
	if err := o.ctx.Err(); err != nil {
		return 0, err
	}
	if err := o.stream.Send(&pb.ImagesServiceBuildResponse{Part: &pb.ImagesServiceBuildResponse_Output{Output: p}}); err != nil {
		return 0, err
	}
	return len(p), nil
}

// clientStream is the calling end of a call.
type clientStream interface {
	Send(*pb.ImagesServiceBuildRequest) error
	CloseSend() error
	Receive() (*pb.ImagesServiceBuildResponse, error)
	Close() error
}

// Call has another machine build req, by a call that open opens: it sends
// the tar archive src, writes the output to log as it comes, and returns
// the image's digest. A Read of src that fails ends the build. Call closes
// src before it returns, and a Close must end a Read under way.
func Call[S clientStream](ctx context.Context, open func(context.Context) (S, error), req Request, src io.ReadCloser, log io.Writer) (digest string, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := open(ctx)
	if err != nil {
		return "", errors.Join(err, src.Close())
	}
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		if err := sendFolder(stream, req, src); err != nil {
			cancel() // never a clean end: half a folder is not built
		}
		// Go's HTTP/2 client doesn't end a stream as its context ends while
		// it waits for more of the request: this ends that wait.
		_ = stream.CloseSend()
	}()
	defer func() {
		cancel()
		src.Close()
		<-sent
		stream.Close()
	}()
	for {
		msg, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			if digest == "" {
				return "", errors.New("imagebuild: the build's answer ended with no digest")
			}
			return digest, nil
		}
		if err != nil {
			return "", err
		}
		if _, err := log.Write(msg.GetOutput()); err != nil {
			return "", fmt.Errorf("imagebuild: pass on the build's output: %w", err)
		}
		digest = msg.GetDigest()
	}
}

// sendFolder sends req, and then src to its end. The error is of a Read: a
// Send fails only as the call has ended, and Receive says why.
func sendFolder(stream clientStream, req Request, src io.Reader) error {
	image := &pb.ImageBuild{Repository: req.Repository, Tag: req.Tag, Platform: req.Platform}
	if stream.Send(&pb.ImagesServiceBuildRequest{Part: &pb.ImagesServiceBuildRequest_Image{Image: image}}) != nil {
		return nil
	}
	buf := make([]byte, chunk)
	for {
		n, err := src.Read(buf)
		if n > 0 && stream.Send(&pb.ImagesServiceBuildRequest{Part: &pb.ImagesServiceBuildRequest_Tar{Tar: buf[:n]}}) != nil {
			return nil
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
