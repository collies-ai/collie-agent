//go:build !darwin && !linux

package secrets

import "github.com/collies-ai/collie-agent/internal/config"

const nativeName = File

func openNative(_ string, p config.Profile) backend { return fileBackend{p.SecretsPath()} }
