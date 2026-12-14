package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/kernel/hypeman/lib/builders"
	"github.com/kernel/hypeman/lib/images"
	"github.com/kernel/hypeman/lib/ingress"
	"github.com/kernel/hypeman/lib/instances"
	"github.com/kernel/hypeman/lib/middleware"
	"github.com/kernel/hypeman/lib/volumes"
)

// InstanceResolver adapts instances.Manager to middleware.ResourceResolver.
type InstanceResolver struct {
	Manager instances.Manager
}

func (r InstanceResolver) Resolve(ctx context.Context, idOrName string) (string, any, error) {
	inst, err := r.Manager.GetInstance(ctx, idOrName)
	if err != nil {
		return "", nil, err
	}
	return inst.Id, inst, nil
}

// instanceIdentityManager is implemented by the instance manager. Wake and export
// resolve identity through it so they never wait behind a queued writer.
type instanceIdentityManager interface {
	ResolveInstanceIdentity(context.Context, string) (*instances.Instance, error)
}

type instanceIdentityResolver struct {
	manager instanceIdentityManager
}

func (r instanceIdentityResolver) Resolve(ctx context.Context, lookup string) (string, any, error) {
	inst, err := r.manager.ResolveInstanceIdentity(ctx, lookup)
	if err != nil {
		return "", nil, err
	}
	return inst.Id, inst, nil
}

// VolumeResolver adapts volumes.Manager to middleware.ResourceResolver.
type VolumeResolver struct {
	Manager volumes.Manager
}

func (r VolumeResolver) Resolve(ctx context.Context, idOrName string) (string, any, error) {
	// Try by ID first, then by name
	vol, err := r.Manager.GetVolume(ctx, idOrName)
	if errors.Is(err, volumes.ErrNotFound) {
		vol, err = r.Manager.GetVolumeByName(ctx, idOrName)
	}
	if err != nil {
		return "", nil, err
	}
	return vol.Id, vol, nil
}

// IngressResolver adapts ingress.Manager to middleware.ResourceResolver.
type IngressResolver struct {
	Manager ingress.Manager
}

func (r IngressResolver) Resolve(ctx context.Context, idOrName string) (string, any, error) {
	ing, err := r.Manager.Get(ctx, idOrName)
	if err != nil {
		return "", nil, err
	}
	return ing.ID, ing, nil
}

// ImageResolver adapts images.Manager to middleware.ResourceResolver.
// Note: Images are looked up by name (OCI reference), not ID.
type ImageResolver struct {
	Manager images.Manager
}

func (r ImageResolver) Resolve(ctx context.Context, name string) (string, any, error) {
	img, err := r.Manager.GetImage(ctx, name)
	if err != nil {
		return "", nil, err
	}
	return img.Name, img, nil
}

// BuilderResolver adapts builders.Manager to middleware.ResourceResolver.
// Builders resolve by opaque ID only; names are non-unique metadata.
type BuilderResolver struct {
	Manager builders.Manager
}

func (r BuilderResolver) Resolve(ctx context.Context, idOrName string) (string, any, error) {
	b, err := r.Manager.GetBuilder(ctx, idOrName)
	if err != nil {
		return "", nil, err
	}
	return b.ID, b, nil
}

// NewResolvers creates Resolvers from the ApiService managers.
func (s *ApiService) NewResolvers() middleware.Resolvers {
	resolvers := middleware.Resolvers{
		Instance: InstanceResolver{Manager: s.InstanceManager},
		Volume:   VolumeResolver{Manager: s.VolumeManager},
		Ingress:  IngressResolver{Manager: s.IngressManager},
		Image:    ImageResolver{Manager: s.ImageManager},
		Builder:  BuilderResolver{Manager: s.BuilderManager},
	}
	if manager, ok := s.InstanceManager.(instanceIdentityManager); ok {
		resolvers.InstanceIdentity = instanceIdentityResolver{manager: manager}
	}
	return resolvers
}

// ResolverErrorResponder handles resolver errors by writing appropriate HTTP responses.
func ResolverErrorResponder(w http.ResponseWriter, err error, lookup string) {
	w.Header().Set("Content-Type", "application/json")

	switch {
	case errors.Is(err, instances.ErrNotFound),
		errors.Is(err, volumes.ErrNotFound),
		errors.Is(err, ingress.ErrNotFound),
		errors.Is(err, images.ErrNotFound),
		errors.Is(err, builders.ErrNotFound):
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"code":"not_found","message":"resource not found"}`))

	case errors.Is(err, instances.ErrAmbiguousName),
		errors.Is(err, volumes.ErrAmbiguousName),
		errors.Is(err, ingress.ErrAmbiguousName):
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"code":"ambiguous","message":"multiple resources match, use full ID"}`))

	case errors.Is(err, images.ErrInvalidName):
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"code":"invalid_name","message":"invalid image reference"}`))

	default:
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"code":"internal_error","message":"failed to resolve resource"}`))
	}
}
