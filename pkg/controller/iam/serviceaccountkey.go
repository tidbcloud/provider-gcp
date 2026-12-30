/*
Copyright 2021 The Crossplane Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package iam

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	xpv1 "github.com/crossplane/crossplane-runtime/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/pkg/event"
	"github.com/crossplane/crossplane-runtime/pkg/logging"
	"github.com/crossplane/crossplane-runtime/pkg/meta"
	"github.com/crossplane/crossplane-runtime/pkg/ratelimiter"
	"github.com/crossplane/crossplane-runtime/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/pkg/resource"
	"github.com/pkg/errors"
	iamv1 "google.golang.org/api/iam/v1"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	"github.com/crossplane/provider-gcp/apis/iam/v1alpha1"
	gcp "github.com/crossplane/provider-gcp/pkg/clients"
	"github.com/crossplane/provider-gcp/pkg/clients/serviceaccountkey"
)

const (
	// error messages
	errNotServiceAccountKey    = "managed resource is not a GCP ServiceAccountKey"
	errGetServiceAccountKey    = "cannot get GCP ServiceAccountKey object via IAM API"
	errCreateServiceAccountKey = "cannot create GCP ServiceAccountKey object via IAM API"
	errDeleteServiceAccountKey = "cannot delete GCP ServiceAccountKey object via IAM API"
	errNoExternalName          = "empty external name"
	// format string for the relative resource names of ServiceAccountKeys built upon rrns of ServiceAccounts
	fmtKeyRelativeResourceName = "%s/keys/%s"
	// format string for invalid service account reference errors
	fmtErrInvalidServiceAccountRef = "invalid service account reference: %v"
	// connection detail keys
	keyPrivateKeyType = "privateKeyType"
	keyPrivateKeyData = "privateKey"
	keyPublicKeyType  = "publicKeyType"
	keyPublicKeyData  = "publicKey"
)

const (
	// envSaKeySecretNamespaces is the comma-separated list of namespaces the
	// provider is allowed to publish ServiceAccountKey connection secrets to.
	// Connection secrets of a ServiceAccountKey contain the private key
	// material of the minted key, so the destination must not be chosen
	// freely by the caller.
	envSaKeySecretNamespaces = "GCP_SA_KEY_SECRET_NAMESPACES"

	// defaultSaKeySecretNamespace is used when envSaKeySecretNamespaces is
	// unset or empty.
	defaultSaKeySecretNamespace = "crossplane-system"

	// errUnknownProviderProject is returned when the ProviderConfig does not
	// specify a project id, in which case a service account project binding
	// cannot be enforced.
	errUnknownProviderProject = "provider project id is unknown, cannot enforce service account project binding"
	// fmtErrMalformedServiceAccountRRN is the error format for service account
	// relative resource names that do not match the expected shape.
	fmtErrMalformedServiceAccountRRN = "service account relative resource name must match projects/<project>/serviceAccounts/<account>, got: %q"
	// fmtErrServiceAccountProjectMismatch is the error format for service
	// account references pointing outside of the provider's project.
	fmtErrServiceAccountProjectMismatch = "service account project %q does not match provider project %q, cross-project service account keys are not allowed"
	// fmtErrSecretNamespaceNotAllowed is the error format for connection
	// secret references pointing outside of the allowed namespaces.
	fmtErrSecretNamespaceNotAllowed = "connection secret namespace %q is not allowed, service account key secrets may only be published to namespaces: %v"
)

// saAccountRRNPattern matches Google Cloud API relative resource names of
// service accounts, i.e., projects/<project>/serviceAccounts/<account>.
var saAccountRRNPattern = regexp.MustCompile(`^projects/([^/]+)/serviceAccounts/([^/]+)$`)

// validateSecretDestination rejects connection secret destinations outside
// the allowed namespaces. Resources without a configured destination are
// accepted: nothing is ever published for them.
func validateSecretDestination(mg resource.ConnectionSecretOwner, allowlist map[string]struct{}) error {
	ref := mg.GetWriteConnectionSecretToReference()
	if ref == nil {
		return nil
	}
	if _, ok := allowlist[ref.Namespace]; !ok {
		return errors.Errorf(fmtErrSecretNamespaceNotAllowed, ref.Namespace, sortedNamespaces(allowlist))
	}
	return nil
}

// connectionPublishGuard guards the reconciler's connection publish chain: it
// validates the destination the runtime actually uses at publish time (the
// runtime refreshes the managed resource between an earlier check and the
// write, so a caller could otherwise swap the namespace in that window).
// No secret — not even an empty observation one — may land outside the
// allowed namespaces. Unpublishing stays unguarded so that cleanup of
// existing resources keeps working.
type connectionPublishGuard struct {
	delegate  managed.ConnectionPublisher
	allowlist map[string]struct{}
}

func (g *connectionPublishGuard) PublishConnection(ctx context.Context, so resource.ConnectionSecretOwner, c managed.ConnectionDetails) (bool, error) {
	if err := validateSecretDestination(so, g.allowlist); err != nil {
		return false, err
	}
	return g.delegate.PublishConnection(ctx, so, c)
}

func (g *connectionPublishGuard) UnpublishConnection(ctx context.Context, so resource.ConnectionSecretOwner, c managed.ConnectionDetails) error {
	return g.delegate.UnpublishConnection(ctx, so, c)
}

// SetupServiceAccountKey adds a controller that reconciles ServiceAccountKeys.
func SetupServiceAccountKey(mgr ctrl.Manager, l logging.Logger, rl workqueue.RateLimiter) error {
	name := managed.ControllerName(v1alpha1.ServiceAccountKeyGroupKind)

	return ctrl.NewControllerManagedBy(mgr).
		Named(name).
		WithOptions(controller.Options{
			RateLimiter: ratelimiter.NewDefaultManagedRateLimiter(rl),
		}).
		For(&v1alpha1.ServiceAccountKey{}).
		Complete(managed.NewReconciler(mgr,
			resource.ManagedKind(v1alpha1.ServiceAccountKeyGroupVersionKind),
			managed.WithInitializers(),
			managed.WithExternalConnecter(&serviceAccountKeyServiceConnector{
				client:                  mgr.GetClient(),
				allowedSecretNamespaces: saKeySecretNamespaceAllowlist(),
			}),
			// Guard the publish chain at the layer that performs the Secret
			// write: the runtime publishes observation details before Create
			// runs and validates the reference it actually uses at publish
			// time, so no secret can land outside the allowlist even if the
			// destination reference changes mid-reconcile.
			managed.WithConnectionPublishers(&connectionPublishGuard{
				delegate: managed.PublisherChain([]managed.ConnectionPublisher{
					managed.NewAPISecretPublisher(mgr.GetClient(), mgr.GetScheme()),
					&managed.DisabledSecretStoreManager{},
				}),
				allowlist: saKeySecretNamespaceAllowlist(),
			}),
			managed.WithLogger(l.WithValues("controller", name)),
			managed.WithRecorder(event.NewAPIRecorder(mgr.GetEventRecorderFor(name)))))
}

// saKeySecretNamespaceAllowlist returns the set of namespaces a ServiceAccountKey
// connection secret may be published to. Because connection secrets carry the
// private key of the minted service account key, the destination namespace must
// not be chosen freely by the caller of the CR.
func saKeySecretNamespaceAllowlist() map[string]struct{} {
	allowlist := map[string]struct{}{}

	for _, ns := range strings.Split(os.Getenv(envSaKeySecretNamespaces), ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			allowlist[ns] = struct{}{}
		}
	}

	if len(allowlist) == 0 {
		allowlist[defaultSaKeySecretNamespace] = struct{}{}
	}

	return allowlist
}

type serviceAccountKeyServiceConnector struct {
	client client.Client
	// allowedSecretNamespaces is the set of namespaces connection secrets may
	// be published to.
	allowedSecretNamespaces map[string]struct{}
}

// Connect sets up SA key external client using credentials from the provider
func (c *serviceAccountKeyServiceConnector) Connect(ctx context.Context, mg resource.Managed) (managed.ExternalClient, error) {
	// projectID is the GCP project of the provider credentials; service account
	// references of ServiceAccountKeys must be bound to it.
	projectID, opts, err := gcp.GetAuthInfo(ctx, c.client, mg)

	if err != nil {
		return nil, err
	}

	s, err := iamv1.NewService(ctx, opts)

	if err != nil {
		return nil, errors.Wrap(err, errNewClient)
	}

	return &serviceAccountKeyExternalClient{
			serviceAccountKeyClient: s.Projects.ServiceAccounts.Keys,
			providerProjectID:       projectID,
			allowedSecretNamespaces: c.allowedSecretNamespaces,
		},
		errors.Wrap(err, errNewClient)
}

type serviceAccountKeyExternalClient struct {
	serviceAccountKeyClient serviceaccountkey.Client
	// providerProjectID is the GCP project of the provider credentials.
	providerProjectID string
	// allowedSecretNamespaces is the set of namespaces connection secrets may
	// be published to.
	allowedSecretNamespaces map[string]struct{}
}

func (s *serviceAccountKeyExternalClient) Observe(ctx context.Context,
	mg resource.Managed) (managed.ExternalObservation, error) {
	cr, ok := mg.(*v1alpha1.ServiceAccountKey)

	if !ok {
		return managed.ExternalObservation{}, errors.New(errNotServiceAccountKey)
	}

	// The reconciler publishes observation connection details before Create
	// runs, so the destination namespace must be validated before any IAM
	// call on non-deleting reconciles; a resource being deleted must keep
	// observing (and deleting) regardless of its secret destination.
	if cr.GetDeletionTimestamp() == nil {
		if err := validateSecretDestination(cr, s.allowedSecretNamespaces); err != nil {
			return managed.ExternalObservation{}, err
		}
	}

	if meta.GetExternalName(cr) == "" {
		return managed.ExternalObservation{
			ResourceExists: false,
		}, nil
	}

	rrn, err := s.resourcePath(cr)

	if err != nil {
		return managed.ExternalObservation{}, errors.Wrap(err, errGetServiceAccountKey)
	}

	getCall := s.serviceAccountKeyClient.Get(rrn)

	if cr.Spec.ForProvider.PublicKeyType != nil && *cr.Spec.ForProvider.PublicKeyType != "" {
		getCall = getCall.PublicKeyType(*cr.Spec.ForProvider.PublicKeyType)
	}

	fromProvider, err := getCall.Context(ctx).Do()

	if err != nil {
		return managed.ExternalObservation{},
			errors.Wrap(resource.IgnoreAny(err, gcp.IsErrorNotFound, gcp.IsErrorForbidden), errGetServiceAccountKey)
	}

	if err := serviceaccountkey.PopulateSaKey(cr, fromProvider); err != nil {
		return managed.ExternalObservation{}, errors.Wrap(err, errGetServiceAccountKey)
	}

	cr.Status.SetConditions(xpv1.Available())

	connDetails, err := getConnectionDetails(cr.Spec.ForProvider.PublicKeyType, fromProvider)

	if err != nil {
		return managed.ExternalObservation{}, errors.Wrap(err, errGetServiceAccountKey)
	}

	return managed.ExternalObservation{
		ResourceExists: true,
		// all service account key parameters are immutable, no update method exists in Google Cloud API for SA keys
		ResourceUpToDate:  true,
		ConnectionDetails: connDetails,
	}, nil
}

// Create https://cloud.google.com/iam/docs/reference/rest/v1/projects.serviceAccounts.keys/create
func (s *serviceAccountKeyExternalClient) Create(ctx context.Context,
	mg resource.Managed) (managed.ExternalCreation, error) {
	cr, ok := mg.(*v1alpha1.ServiceAccountKey)

	if !ok {
		return managed.ExternalCreation{}, errors.New(errNotServiceAccountKey)
	}

	cr.SetConditions(xpv1.Creating())
	// The first parameter to the Create method is the resource name of the GCP service account
	// which the service account key belongs to. Retry resolution because reference could have been altered
	// between invocations of Observe and Create
	saPath, err := s.referencedServiceAccountPath(cr)

	if err != nil {
		return managed.ExternalCreation{}, errors.Wrap(err, errCreateServiceAccountKey)
	}

	// The connection secret of a ServiceAccountKey carries the private key of
	// the minted key. Refuse to mint a key if the caller chose a destination
	// outside the allowed namespaces. (The publish path is guarded separately;
	// this pre-create check stops the mint itself.)
	if ref := cr.GetWriteConnectionSecretToReference(); ref != nil {
		if err := validateSecretDestination(cr, s.allowedSecretNamespaces); err != nil {
			return managed.ExternalCreation{}, err
		}
	}

	req := s.serviceAccountKeyClient.Create(saPath, &iamv1.CreateServiceAccountKeyRequest{
		KeyAlgorithm:   gcp.StringValue(cr.Spec.ForProvider.KeyAlgorithm),
		PrivateKeyType: gcp.StringValue(cr.Spec.ForProvider.PrivateKeyType),
	})

	fromProvider, err := req.Context(ctx).Do()
	if err != nil {
		return managed.ExternalCreation{}, errors.Wrap(err, errCreateServiceAccountKey)
	}
	connDetails, err := getConnectionDetails(cr.Spec.ForProvider.PublicKeyType, fromProvider)
	if err != nil {
		return managed.ExternalCreation{}, errors.Wrap(err, errCreateServiceAccountKey)
	}
	keyID, err := serviceaccountkey.ParseKeyIDFromRrn(fromProvider.Name)
	if err != nil {
		return managed.ExternalCreation{}, errors.Wrap(err, errCreateServiceAccountKey)
	}

	meta.SetExternalName(cr, keyID) // set external name to key id parsing it from Google Cloud API relative resource name

	return managed.ExternalCreation{
		ExternalNameAssigned: true,
		ConnectionDetails:    connDetails,
	}, nil
}

func (s *serviceAccountKeyExternalClient) Update(_ context.Context,
	_ resource.Managed) (managed.ExternalUpdate, error) {
	// ServiceAccountKeys are immutable, i.e.,GCP IAM Rest API does not provide an update method:
	// https://cloud.google.com/iam/docs/reference/rest/v1/projects.serviceAccounts.keys
	return managed.ExternalUpdate{}, nil
}

func (s *serviceAccountKeyExternalClient) Delete(ctx context.Context, mg resource.Managed) error {
	cr, ok := mg.(*v1alpha1.ServiceAccountKey)

	if !ok {
		return errors.New(errNotServiceAccountKey)
	}

	rrn, err := s.resourcePath(cr)

	if err != nil {
		return errors.Wrap(err, errDeleteServiceAccountKey)
	}

	_, err = s.serviceAccountKeyClient.Delete(rrn).Context(ctx).Do()

	return errors.Wrap(resource.Ignore(gcp.IsErrorNotFound, err), errDeleteServiceAccountKey)
}

// referencedServiceAccountPath returns the external name of the service account which saKey belongs to
func (s *serviceAccountKeyExternalClient) referencedServiceAccountPath(saKey *v1alpha1.ServiceAccountKey) (string, error) {
	// we assume Google Cloud API relative resource name (aka resource path) of the ServiceAccount is stored in spec.ForProvider.ServiceAccount
	saRRN := gcp.StringValue(saKey.Spec.ForProvider.ServiceAccount)

	if saRRN == "" {
		return "", fmt.Errorf(fmtErrInvalidServiceAccountRef, saKey.Spec.ForProvider.ServiceAccountReferer)
	}

	// The RRN must exactly match projects/<project>/serviceAccounts/<account>.
	// Anything else (paths, queries, partial RRNs) is rejected so that the
	// value can never be smuggled past the project binding below.
	match := saAccountRRNPattern.FindStringSubmatch(saRRN)

	if match == nil || match[1] == "." || match[1] == ".." || match[2] == "." || match[2] == ".." {
		return "", errors.Errorf(fmtErrMalformedServiceAccountRRN, saRRN)
	}

	// Tenant isolation: a ServiceAccountKey must always live in the project of
	// the provider credentials. Otherwise any principal able to create this
	// cluster-scoped CR could mint a key for an arbitrary service account the
	// provider credential can access.
	if s.providerProjectID == "" {
		return "", errors.New(errUnknownProviderProject)
	}

	if !strings.EqualFold(match[1], s.providerProjectID) {
		return "", errors.Errorf(fmtErrServiceAccountProjectMismatch, match[1], s.providerProjectID)
	}

	return saRRN, nil
}

// resourcePath yields the Google Cloud API relative resource name for the ServiceAccountKey resource
//   returns <the relative resource name>, <whether the external name annotation is non-empty>, <error encountered during resolution>
func (s *serviceAccountKeyExternalClient) resourcePath(saKey *v1alpha1.ServiceAccountKey) (string, error) {
	if saPath, err := s.referencedServiceAccountPath(saKey); err != nil {
		return "", err
	} else if extName := meta.GetExternalName(saKey); extName == "" {
		return "", errors.New(errNoExternalName)
	} else {
		return fmt.Sprintf(fmtKeyRelativeResourceName, saPath, extName), nil
	}
}

// sortedNamespaces returns a sorted slice of the given namespace allowlist for
// use in error messages.
func sortedNamespaces(allowlist map[string]struct{}) []string {
	namespaces := make([]string, 0, len(allowlist))

	for ns := range allowlist {
		namespaces = append(namespaces, ns)
	}

	sort.Strings(namespaces)

	return namespaces
}

func getConnectionDetails(publicKeyType *string, fromProvider *iamv1.ServiceAccountKey) (result managed.ConnectionDetails, err error) {
	result = make(map[string][]byte, 4)

	if fromProvider.PublicKeyData != "" {
		if result[keyPublicKeyData], err = base64.StdEncoding.DecodeString(fromProvider.PublicKeyData); err != nil {
			return
		}
		// only provided optionally in keys.get responses
		if publicKeyType != nil {
			result[keyPublicKeyType] = []byte(*publicKeyType)
		}
	}

	// only provided in keys.create responses
	if fromProvider.PrivateKeyData != "" {
		if result[keyPrivateKeyData], err = base64.StdEncoding.DecodeString(fromProvider.PrivateKeyData); err != nil {
			return
		}
		// only provided in keys.create responses
		result[keyPrivateKeyType] = []byte(fromProvider.PrivateKeyType)
	}

	return
}
