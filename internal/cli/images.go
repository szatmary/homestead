package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/bytesize"
)

// The image commands, which call ImagesService: image list and image rm.

// listImages is `homestead image list`: a row for each tag of the cluster's
// registry, with the size of its image, then the registry's size in all,
// in the units the Doctor and the page write sizes in.
func (c *invocation) listImages(args []string) error {
	if _, err := c.parse("image list", args, NoOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.images.List(context.Background(), &pb.ImagesServiceListRequest{})
	if err != nil {
		return r.imageFail(err)
	}
	if len(resp.GetImages()) == 0 {
		fmt.Fprintln(c.out, "No images.")
		return nil
	}
	tw := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "REPOSITORY\tTAG\tSIZE")
	for _, img := range resp.GetImages() {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", img.GetRepository(), img.GetTag(), bytesize.Words(img.GetSizeBytes()))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "%s in all\n", bytesize.Words(resp.GetTotalBytes()))
	return nil
}

// removeImage is `homestead image rm REPOSITORY:TAG`: it deletes a tag.
func (c *invocation) removeImage(args []string) error {
	image, err := c.parse("image rm", args, Operand{Name: "REPOSITORY:TAG"}, noFlags)
	if err != nil {
		return err
	}
	// No repository's name holds ":", nor does a tag.
	repo, tag, _ := strings.Cut(image, ":")
	if repo == "" || tag == "" {
		return usageError{fmt.Errorf("image rm takes REPOSITORY:TAG, as team/app:1.0, and was given %q", image)}
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if _, err := r.images.Remove(context.Background(), &pb.ImagesServiceRemoveRequest{Repository: repo, Tag: tag}); err != nil {
		return r.imageFail(err)
	}
	fmt.Fprintf(c.out, "Image %s:%s is deleted.\n", repo, tag)
	return nil
}

// imageFail is fail, for an image command's call: its Unavailable says, in
// the cluster's message, whether the registry or the leader can't be
// reached, so it is told as it came.
func (r *remoteCluster) imageFail(err error) error {
	if a, ok := answer(err); ok && a.Code() == connect.CodeUnavailable {
		return errors.New(a.Message())
	}
	return r.fail(err)
}
