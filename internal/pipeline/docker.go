package pipeline

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/execx"
)

// buildImage shells out to `docker build` through runner, tagging the
// image once per entry in img.Tags.
func (p *Pipeline) buildImage(ctx context.Context, runner execx.CommandRunner, logger *log.Logger, timeout time.Duration, img *config.Image) error {
	buildContext := filepath.Join(p.projectDir, img.Context)
	dockerfile := filepath.Join(p.projectDir, img.Dockerfile)

	args := []string{"build", "-f", dockerfile}
	for _, tag := range img.Tags {
		args = append(args, "-t", ref(img, tag))
	}
	args = append(args, buildContext)

	logger.Printf("[%s] docker %s", img.Label(), strings.Join(args, " "))
	return execOn(ctx, runner, timeout, "", "docker", args...)
}

// pushImage shells out to `docker push` through runner, once per
// configured tag.
func (p *Pipeline) pushImage(ctx context.Context, runner execx.CommandRunner, logger *log.Logger, timeout time.Duration, img *config.Image) error {
	for _, tag := range img.Tags {
		r := ref(img, tag)
		logger.Printf("[%s] docker push %s", img.Label(), r)
		if err := execOn(ctx, runner, timeout, "", "docker", "push", r); err != nil {
			return fmt.Errorf("pushing %s: %w", r, err)
		}
	}
	return nil
}

// pushedDigest reads back the registry digest the push of img resolved to
// (docker records it as a RepoDigest once pushed). It's informational, so
// a failure logs and yields "" rather than failing a run that pushed fine.
func (p *Pipeline) pushedDigest(ctx context.Context, runner execx.CommandRunner, logger *log.Logger, img *config.Image) string {
	if len(img.Tags) == 0 {
		return ""
	}
	out, err := withDeadline(ctx, time.Minute, func(ctx context.Context) ([]byte, error) {
		return runner.Output(ctx, "", "docker", "image", "inspect",
			"--format", "{{range .RepoDigests}}{{println .}}{{end}}", ref(img, img.Tags[0]))
	})
	if err != nil {
		logger.Printf("[%s] warning: couldn't read back the pushed digest: %v", img.Label(), err)
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if digest, ok := strings.CutPrefix(strings.TrimSpace(line), img.Repository+"@"); ok {
			return digest
		}
	}
	return ""
}

func ref(img *config.Image, tag string) string {
	return img.Repository + ":" + tag
}
