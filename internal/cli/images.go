package cli

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/bytesize"
	"github.com/szatmary/homestead/internal/enumword"
	"github.com/szatmary/homestead/internal/printable"
	"github.com/szatmary/homestead/internal/registry"
)

// The image commands, which call ImagesService: image list, image check and
// image rm.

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

// checkImages is `homestead image check`: a row for each container, with
// whether it runs the image its file's tag names now.
func (c *invocation) checkImages(args []string) error {
	if _, err := c.parse("image check", args, NoOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.images.Check(context.Background(), &pb.ImagesServiceCheckRequest{})
	if err != nil {
		return r.fail(err)
	}
	if len(resp.GetChecks()) == 0 {
		fmt.Fprintln(c.out, "No containers.")
		return nil
	}
	tw := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "CONTAINER\tIMAGE\tSTATE")
	for _, check := range resp.GetChecks() {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", check.GetContainer(), check.GetImage(), checkSummary(check))
	}
	return tw.Flush()
}

// checkSummary is check's state, then, in brackets, the versions it knows of
// an update, and why it can't tell more.
func checkSummary(check *pb.ImageCheck) string {
	var more []string
	switch was, is := printable.Text(check.GetVersion()), printable.Text(check.GetNewVersion()); {
	case was != "" && is != "":
		more = append(more, was+" to "+is)
	case is != "":
		more = append(more, "to "+is)
	case was != "":
		more = append(more, "from "+was)
	}
	if why := printable.Text(check.GetError()); why != "" {
		more = append(more, why)
	}
	summary := enumword.Plain(check.GetState())
	if len(more) > 0 {
		summary += " (" + strings.Join(more, "; ") + ")"
	}
	return summary
}

// removeImage is `homestead image rm REPOSITORY:TAG`: it deletes a tag. The
// image may be named as a container file names it, under the cluster's
// registry's host.
func (c *invocation) removeImage(args []string) error {
	image, err := c.parse("image rm", args, Operand{Name: "REPOSITORY:TAG"}, noFlags)
	if err != nil {
		return err
	}
	repo, tag, err := imageNamed("image rm", image)
	if err != nil {
		return err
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

// imageNamed returns the repository and tag of image, which command was
// given as REPOSITORY:TAG.
func imageNamed(command, image string) (repo, tag string, err error) {
	// No repository's name holds ":", nor does a tag.
	repo, tag, _ = strings.Cut(strings.TrimPrefix(image, registry.ClusterHost+"/"), ":")
	if repo == "" || tag == "" {
		return "", "", usageError{fmt.Errorf("%s takes REPOSITORY:TAG, as team/app:1.0, and was given %q", command, image)}
	}
	return repo, tag, nil
}

// imageFail is fail, for an image command's call: its Unavailable is the
// registry that can't be reached, and the cluster's message says why, as
// that its copy in charge doesn't answer, or that no leader is known.
func (r *remoteCluster) imageFail(err error) error {
	if a, ok := answer(err); ok && a.Code() == connect.CodeUnavailable {
		return fmt.Errorf("the registry can't be reached now: %s", a.Message())
	}
	return r.fail(err)
}
