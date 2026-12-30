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
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	xpv1 "github.com/crossplane/crossplane-runtime/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/pkg/resource"
	"github.com/crossplane/crossplane-runtime/pkg/resource/fake"
	"github.com/crossplane/crossplane-runtime/pkg/test"

	"github.com/crossplane/provider-gcp/apis/iam/v1alpha1"
)

const (
	reconcilerTestKeyName       = "reconciler-test-key"
	reconcilerTestAllowedNS     = defaultSaKeySecretNamespace
	reconcilerTestDisallowedNS  = "attacker-namespace"
	reconcilerTestConnectionKey = "privateKey"
	reconcilerTestConnectionVal = "minted-private-key"
)

// stubExternalConnecter hands the reconciler a canned external client so the
// test controls exactly what Observe/Create return.
type stubExternalConnecter struct {
	client managed.ExternalClient
}

func (c *stubExternalConnecter) Connect(_ context.Context, _ resource.Managed) (managed.ExternalClient, error) {
	return c.client, nil
}

func (c *stubExternalConnecter) Disconnect(_ context.Context) error { return nil }

type stubExternalClient struct {
	observation managed.ExternalObservation
	observeErr  error
	createErr   error
	created     bool
	deleted     bool
}

func (s *stubExternalClient) Observe(_ context.Context, _ resource.Managed) (managed.ExternalObservation, error) {
	return s.observation, s.observeErr
}

func (s *stubExternalClient) Create(_ context.Context, _ resource.Managed) (managed.ExternalCreation, error) {
	s.created = true
	return managed.ExternalCreation{
		ExternalNameAssigned: true,
		ConnectionDetails: managed.ConnectionDetails{
			reconcilerTestConnectionKey: []byte("minted-private-key"),
		},
	}, s.createErr
}

func (s *stubExternalClient) Update(_ context.Context, _ resource.Managed) (managed.ExternalUpdate, error) {
	return managed.ExternalUpdate{}, nil
}

func (s *stubExternalClient) Delete(_ context.Context, _ resource.Managed) error {
	s.deleted = true
	return nil
}

func newReconcilerTestKey(namespace string, deleting bool) *v1alpha1.ServiceAccountKey {
	key := &v1alpha1.ServiceAccountKey{
		ObjectMeta: metav1.ObjectMeta{
			Name: reconcilerTestKeyName,
		},
		Spec: v1alpha1.ServiceAccountKeySpec{
			ForProvider: v1alpha1.ServiceAccountKeyParameters{
				ServiceAccountReferer: v1alpha1.ServiceAccountReferer{
					ServiceAccount: &[]string{"projects/test-project/serviceAccounts/test-sa@test-project.iam.gserviceaccount.com"}[0],
				},
			},
			ResourceSpec: xpv1.ResourceSpec{
				WriteConnectionSecretToReference: &xpv1.SecretReference{
					Name:      reconcilerTestKeyName,
					Namespace: namespace,
				},
			},
		},
	}
	if deleting {
		now := metav1.Now()
		key.SetDeletionTimestamp(&now)
	}
	return key
}

func fakeSchemeForTest(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

// TestReconcilerRefusesSecretWritesOutsideAllowlist is the reconciler-level
// acceptance test for the namespace allowlist: no Secret — not even an empty
// observation one — may be written to a namespace outside the allowlist,
// while deletion of existing resources keeps working.
//
// Note on error visibility: when the guard refuses a publish, the runtime
// records a ReconcileError condition and returns no reconcile error if the
// status update succeeds (errors.Wrap(nil, …) is nil), so the guard's effect
// is asserted via the ReconcileError condition and zero Secret writes.
func TestReconcilerRefusesSecretWritesOutsideAllowlist(t *testing.T) {
	cases := map[string]struct {
		namespace                 string
		deleting                  bool
		observation               managed.ExternalObservation
		wantReconcileError        bool
		wantDeleted               bool
		wantSecretNamespaces      []string
		wantSecretConnectionValue string
	}{
		"FirstReconcileDisallowedNamespace": {
			// Observe reports the key does not exist yet; the reconciler would
			// publish the (empty) observation connection details before Create
			// runs. The guard must refuse that write.
			namespace:            reconcilerTestDisallowedNS,
			observation:          managed.ExternalObservation{ResourceExists: false},
			wantReconcileError:   true,
			wantSecretNamespaces: []string{},
		},
		"SubsequentReconcileDisallowedNamespace": {
			// Observe reports an existing key with (public) connection
			// details; the reconciler would publish those every reconcile.
			// The guard must refuse that write.
			namespace: reconcilerTestDisallowedNS,
			observation: managed.ExternalObservation{
				ResourceExists:    true,
				ResourceUpToDate:  true,
				ConnectionDetails: managed.ConnectionDetails{"publicKey": []byte("public")},
			},
			wantReconcileError:   true,
			wantSecretNamespaces: []string{},
		},
		"AllowedNamespacePublishes": {
			// Positive control: the allowlisted namespace gets the secret with
			// the minted key material.
			namespace: reconcilerTestAllowedNS,
			observation: managed.ExternalObservation{
				ResourceExists: false,
			},
			wantSecretNamespaces:      []string{reconcilerTestAllowedNS, reconcilerTestAllowedNS}, // observation + creation publishes
			wantSecretConnectionValue: reconcilerTestConnectionVal,
		},
		"DeletionOfDisallowedResourcePreserved": {
			// A resource being deleted must keep observing and deleting even
			// though its secret destination is (now) disallowed.
			namespace:            reconcilerTestDisallowedNS,
			deleting:             true,
			observation:          managed.ExternalObservation{ResourceExists: true},
			wantDeleted:          true,
			wantSecretNamespaces: []string{},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ext := &stubExternalClient{observation: tc.observation}
			key := newReconcilerTestKey(tc.namespace, tc.deleting)

			var statusUpdated []*v1alpha1.ServiceAccountKey
			var createdSecrets []*corev1.Secret

			scheme := fakeSchemeForTest(t)
			m := &fake.Manager{
				Client: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						switch o := obj.(type) {
						case *v1alpha1.ServiceAccountKey:
							key.DeepCopyInto(o)
							return nil
						case *corev1.Secret:
							return kerrors.NewNotFound(corev1.Resource("secrets"), o.GetName())
						}
						return nil
					}),
					MockCreate: test.NewMockCreateFn(nil, func(obj client.Object) error {
						if s, ok := obj.(*corev1.Secret); ok {
							createdSecrets = append(createdSecrets, s)
						}
						return nil
					}),
					MockStatusUpdate: test.MockSubResourceUpdateFn(func(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
						if k, ok := obj.(*v1alpha1.ServiceAccountKey); ok {
							statusUpdated = append(statusUpdated, k)
						}
						return nil
					}),
					MockUpdate: test.NewMockUpdateFn(nil),
				},
				Scheme: scheme,
			}

			allow := map[string]struct{}{reconcilerTestAllowedNS: {}}
			r := managed.NewReconciler(m,
				resource.ManagedKind(v1alpha1.ServiceAccountKeyGroupVersionKind),
				managed.WithInitializers(),
				managed.WithExternalConnecter(&stubExternalConnecter{client: ext}),
				managed.WithConnectionPublishers(&connectionPublishGuard{
					delegate: managed.PublisherChain([]managed.ConnectionPublisher{
						managed.NewAPISecretPublisher(m.GetClient(), m.GetScheme()),
						&managed.DisabledSecretStoreManager{},
					}),
					allowlist: allow,
				}),
			)

			if _, reconcileErr := r.Reconcile(context.Background(), reconcile.Request{
				NamespacedName: types.NamespacedName{Name: reconcilerTestKeyName},
			}); reconcileErr != nil {
				t.Errorf("reconcile error (only expected when the status update itself fails): %v", reconcileErr)
			}

			// zero-or-matching Secret writes only
			for i, s := range createdSecrets {
				t.Logf("[verify] created[%d]: ns=%s data=%v", i, s.GetNamespace(), s.Data)
			}
			gotNamespaces := make([]string, 0, len(createdSecrets))
			for _, s := range createdSecrets {
				gotNamespaces = append(gotNamespaces, s.GetNamespace())
			}
			if tc.wantSecretNamespaces == nil {
				tc.wantSecretNamespaces = []string{}
			}
			if diff := cmp.Diff(tc.wantSecretNamespaces, gotNamespaces); diff != "" {
				t.Errorf("published secret namespaces differ, -want +got:\n%s", diff)
			}
			// every write must target the allowlisted namespace; the final
			// state of the secret must carry the minted key material (the
			// first write is the empty observation publish, the second
			// carries the creation details).
			for _, s := range createdSecrets {
				if s.GetNamespace() != reconcilerTestAllowedNS {
					t.Errorf("secret written to disallowed namespace %q", s.GetNamespace())
				}
			}
			if tc.wantSecretConnectionValue != "" && len(createdSecrets) > 0 {
				last := createdSecrets[len(createdSecrets)-1]
				if string(last.Data[reconcilerTestConnectionKey]) != tc.wantSecretConnectionValue {
					t.Errorf("final published secret must carry the minted key material, got: %s", last.Data[reconcilerTestConnectionKey])
				}
			}

			// disallowed destinations must surface a ReconcileError condition
			reconcileErrorSeen := false
			for _, k := range statusUpdated {
				if c := k.GetCondition(xpv1.TypeSynced); c.Reason == xpv1.ReasonReconcileError {
					reconcileErrorSeen = true
					if !strings.Contains(c.Message, tc.namespace) {
						t.Errorf("ReconcileError condition must name the disallowed namespace %q, got: %s", tc.namespace, c.Message)
					}
				}
			}
			if tc.wantReconcileError && !reconcileErrorSeen {
				t.Errorf("expected a ReconcileError condition on the resource for a disallowed destination")
			}

			if ext.deleted != tc.wantDeleted {
				t.Errorf("external Delete called = %v, want %v", ext.deleted, tc.wantDeleted)
			}
		})
	}
}

// TestPublishGuardRejectsDisallowedNamespace pins the guard's contract
// directly: disallowed destinations error out before the delegate runs.
func TestPublishGuardRejectsDisallowedNamespace(t *testing.T) {
	var delegateCalled bool
	delegate := managed.ConnectionPublisherFns{
		PublishConnectionFn: func(_ context.Context, _ resource.ConnectionSecretOwner, _ managed.ConnectionDetails) (bool, error) {
			delegateCalled = true
			return true, nil
		},
	}

	g := &connectionPublishGuard{
		delegate:  delegate,
		allowlist: map[string]struct{}{reconcilerTestAllowedNS: {}},
	}

	mg := newReconcilerTestKey(reconcilerTestDisallowedNS, false)
	_, err := g.PublishConnection(context.Background(), mg, managed.ConnectionDetails{"k": []byte("v")})
	if err == nil {
		t.Fatalf("guard must reject a disallowed namespace")
	}
	if !strings.Contains(err.Error(), reconcilerTestDisallowedNS) {
		t.Errorf("guard error must name the disallowed namespace, got: %v", err)
	}
	if delegateCalled {
		t.Errorf("guard must not invoke the delegate for a disallowed namespace")
	}
}
