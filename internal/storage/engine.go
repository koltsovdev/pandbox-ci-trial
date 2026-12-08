package storage

import (
	"context"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
)

// EngineAPI is the part of the Docker Engine API a measurement reads. Every
// call is a GET.
type EngineAPI interface {
	Info(context.Context) (system.Info, error)
	ServerVersion(context.Context) (string, string, error)
	Containers(context.Context) ([]container.Summary, error)
	Inspect(context.Context, string) (container.InspectResponse, error)
	DiskUsage(context.Context) (client.DiskUsageResult, error)
}

// DockerEngine reads the Engine named by the standard Docker environment.
type DockerEngine struct{ Client *client.Client }

// NewDockerEngine connects with the standard Docker environment variables.
func NewDockerEngine() (DockerEngine, error) {
	c, err := client.New(client.FromEnv, client.WithUserAgent("pandbox-storage"))
	return DockerEngine{Client: c}, err
}

func (e DockerEngine) Info(ctx context.Context) (system.Info, error) {
	r, err := e.Client.Info(ctx, client.InfoOptions{})
	return r.Info, err
}

func (e DockerEngine) ServerVersion(ctx context.Context) (string, string, error) {
	r, err := e.Client.ServerVersion(ctx, client.ServerVersionOptions{})
	return r.Version, r.APIVersion, err
}

func (e DockerEngine) Containers(ctx context.Context) ([]container.Summary, error) {
	r, err := e.Client.ContainerList(ctx, client.ContainerListOptions{All: true})
	return r.Items, err
}

func (e DockerEngine) Inspect(ctx context.Context, id string) (container.InspectResponse, error) {
	r, err := e.Client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	return r.Container, err
}

// DiskUsage asks for every object type with per-object detail. The Engine
// computes it on demand; its cost grows with the number of objects and files.
func (e DockerEngine) DiskUsage(ctx context.Context) (client.DiskUsageResult, error) {
	return e.Client.DiskUsage(ctx, client.DiskUsageOptions{Containers: true, Images: true, Volumes: true, BuildCache: true, Verbose: true})
}

// SandboxDiskUsage skips images and build cache for the periodic statistics pass.
func (e DockerEngine) SandboxDiskUsage(ctx context.Context) (client.DiskUsageResult, error) {
	return e.Client.DiskUsage(ctx, client.DiskUsageOptions{Containers: true, Volumes: true, Verbose: true})
}
