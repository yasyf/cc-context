package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/yasyf/cc-context/internal/gtapi"
	"github.com/yasyf/cc-context/internal/harness"
	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/vcs"
)

type repositoryVCSConfig struct {
	VCS struct {
		Queue string `toml:"queue"`
		Stack string `toml:"stack"`
	} `toml:"vcs"`
	Trunk     gtapi.TrunkSSMConfig `toml:"trunk"`
	Generated []regenGenerator     `toml:"generated"`
}

func repoConfigPaths(ctx context.Context) []string {
	if harness.Detect(ctx).IsCursor() {
		return []string{cursorRegenFile, regenFile}
	}
	return []string{regenFile, cursorRegenFile}
}

func readRepositoryVCSConfig(ctx context.Context, root string) (repositoryVCSConfig, error) {
	var config repositoryVCSConfig
	directory, err := os.OpenRoot(root)
	if err != nil {
		return config, fmt.Errorf("open repository configuration root: %w", err)
	}
	defer func() { _ = directory.Close() }()

	candidates := repoConfigPaths(ctx)
	var raw []byte
	var loadedPath string
	for _, path := range candidates {
		data, err := directory.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return config, fmt.Errorf("read %s: %w", path, err)
		}
		raw, loadedPath = data, path
		break
	}
	if loadedPath == "" {
		trunk, err := vcs.ResolveTrunk(ctx, render.Dir(root), "origin")
		if errors.Is(err, vcs.ErrNoTrunk) {
			return config, nil
		}
		if err != nil {
			return config, fmt.Errorf("resolve repository configuration branch: %w", err)
		}
		for _, path := range candidates {
			listed, err := render.RunCLI(ctx, render.Dir(root), "git", []string{"ls-tree", "--full-tree", "--name-only", string(trunk.Ref()), "--", path})
			if err != nil {
				return config, fmt.Errorf("look for %s on %s: %w", path, trunk.Ref(), err)
			}
			if strings.TrimSpace(listed) == "" {
				continue
			}
			committed, err := render.RunCLI(ctx, render.Dir(root), "git", []string{"show", string(trunk.Ref()) + ":" + path})
			if err != nil {
				return config, fmt.Errorf("read %s on %s: %w", path, trunk.Ref(), err)
			}
			raw, loadedPath = []byte(committed), path
			break
		}
		if loadedPath == "" {
			return config, nil
		}
	}
	if err := toml.Unmarshal(raw, &config); err != nil {
		return config, fmt.Errorf("parse %s: %w", loadedPath, err)
	}
	return config, nil
}
