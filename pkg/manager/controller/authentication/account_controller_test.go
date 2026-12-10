/*
Copyright AppsCode Inc. and Contributors.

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

package authentication

import (
	"context"
	"errors"
	"testing"

	authenticationv1alpha1 "github.com/kluster-manager/cluster-auth/apis/authentication/v1alpha1"
	"github.com/kluster-manager/cluster-auth/pkg/common"

	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func account(name, username string) *authenticationv1alpha1.Account {
	return &authenticationv1alpha1.Account{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: "account-uid"},
		Spec:       authenticationv1alpha1.AccountSpec{Username: username},
	}
}

// tokenSecret is a ready token Secret for the Account's ServiceAccount, so that Reconcile does not
// wait for the token controller, which the fake client does not run.
func tokenSecret(accName string) *core.Secret {
	return &core.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        accName + "-token-abcde",
			Namespace:   common.AddonAgentInstallNamespace,
			Annotations: map[string]string{core.ServiceAccountNameKey: accName},
		},
		Type: core.SecretTypeServiceAccountToken,
		Data: map[string][]byte{"ca.crt": []byte("ca"), "token": []byte("token")},
	}
}

func newReconciler(t *testing.T, objs ...client.Object) *AccountReconciler {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := authenticationv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&authenticationv1alpha1.Account{}).Build()
	return &AccountReconciler{Client: c, Scheme: s}
}

func reconcileAccount(r *AccountReconciler, name string) error {
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
	return err
}

func TestServiceAccountImpersonationIsNamespaced(t *testing.T) {
	acc := account("ace.sa.monitoring.trickster", "system:serviceaccount:monitoring:trickster")
	// left by an older version: a ClusterRole that allows the ServiceAccount name in every namespace
	old := &rbac.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: acc.Name + ".impersonate"},
		Rules: []rbac.PolicyRule{{
			APIGroups: []string{""}, Resources: []string{"serviceaccounts"},
			Verbs: []string{"impersonate"}, ResourceNames: []string{"trickster"},
		}},
	}
	r := newReconciler(t, acc, tokenSecret(acc.Name), old)
	if err := reconcileAccount(r, acc.Name); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	ctx := context.Background()

	var cr rbac.ClusterRole
	if err := r.Get(ctx, client.ObjectKey{Name: acc.Name + ".impersonate"}, &cr); err != nil {
		t.Fatal(err)
	}
	for _, rule := range cr.Rules {
		for _, res := range rule.Resources {
			if res == "serviceaccounts" {
				t.Errorf("ClusterRole still grants serviceaccounts impersonation in every namespace: %+v", rule)
			}
		}
	}

	var role rbac.Role
	if err := r.Get(ctx, client.ObjectKey{Namespace: "monitoring", Name: acc.Name + ".impersonate"}, &role); err != nil {
		t.Fatalf("Role in the ServiceAccount's namespace: %v", err)
	}
	if len(role.Rules) != 1 || len(role.Rules[0].ResourceNames) != 1 || role.Rules[0].ResourceNames[0] != "trickster" ||
		role.Rules[0].Resources[0] != "serviceaccounts" || role.Rules[0].Verbs[0] != "impersonate" {
		t.Errorf("Role rules = %+v, want impersonate serviceaccounts/trickster", role.Rules)
	}

	var rb rbac.RoleBinding
	if err := r.Get(ctx, client.ObjectKey{Namespace: "monitoring", Name: acc.Name + ".impersonate"}, &rb); err != nil {
		t.Fatalf("RoleBinding in the ServiceAccount's namespace: %v", err)
	}
	if rb.RoleRef.Kind != "Role" || rb.RoleRef.Name != role.Name || len(rb.Subjects) != 1 ||
		rb.Subjects[0].Kind != "ServiceAccount" || rb.Subjects[0].Name != acc.Name ||
		rb.Subjects[0].Namespace != common.AddonAgentInstallNamespace {
		t.Errorf("RoleBinding = %+v / %+v", rb.RoleRef, rb.Subjects)
	}

	var rbs rbac.RoleBindingList
	if err := r.List(ctx, &rbs); err != nil {
		t.Fatal(err)
	}
	if len(rbs.Items) != 1 {
		t.Errorf("got %d RoleBindings, want only the one in monitoring", len(rbs.Items))
	}
}

func TestUserImpersonation(t *testing.T) {
	acc := account("ace.user.4", "ace.user.4")
	r := newReconciler(t, acc, tokenSecret(acc.Name))
	if err := reconcileAccount(r, acc.Name); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var cr rbac.ClusterRole
	if err := r.Get(context.Background(), client.ObjectKey{Name: "ace.user.4.impersonate"}, &cr); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, rule := range cr.Rules {
		if len(rule.Resources) == 1 && rule.Resources[0] == "users" {
			found = len(rule.ResourceNames) == 1 && rule.ResourceNames[0] == "ace.user.4"
		}
	}
	if !found {
		t.Errorf("ClusterRole rules = %+v, want impersonate users/ace.user.4", cr.Rules)
	}
	var got authenticationv1alpha1.Account
	if err := r.Get(context.Background(), client.ObjectKey{Name: acc.Name}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != authenticationv1alpha1.AccountPhaseCurrent {
		t.Errorf("phase = %q, want %q", got.Status.Phase, authenticationv1alpha1.AccountPhaseCurrent)
	}
}

func TestInvalidUsernameIsRefused(t *testing.T) {
	tests := []struct {
		name, username string
	}{
		{"ace.user.4", "ace.user.5"},
		{"ace.user.4", "admin"},
		{"admin", "admin"},
		{"kubernetes-admin", "kubernetes-admin"},
		{"ace.user.4", ""},
		{"ace.sa.x", "system:serviceaccount:kube-system"},
		{"ace.sa.x", "system:serviceaccount::name"},
		{"ace.sa.x", "x-system:serviceaccount:ns:name"},
	}
	for _, tt := range tests {
		t.Run(tt.name+"/"+tt.username, func(t *testing.T) {
			acc := account(tt.name, tt.username)
			// an impersonation grant made for it earlier is removed
			ref := *metav1.NewControllerRef(acc, authenticationv1alpha1.GroupVersion.WithKind("Account"))
			cr := &rbac.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: tt.name + ".impersonate", OwnerReferences: []metav1.OwnerReference{ref}}}
			crb := &rbac.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: tt.name + ".impersonate", OwnerReferences: []metav1.OwnerReference{ref}},
				RoleRef:    rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "ClusterRole", Name: tt.name + ".impersonate"},
			}
			r := newReconciler(t, acc, tokenSecret(tt.name), cr, crb)

			err := reconcileAccount(r, tt.name)
			if !errors.Is(err, reconcile.TerminalError(nil)) {
				t.Fatalf("Reconcile error = %v, want a terminal error", err)
			}
			ctx := context.Background()
			for _, obj := range []client.Object{&rbac.ClusterRole{}, &rbac.ClusterRoleBinding{}} {
				if err := r.Get(ctx, client.ObjectKey{Name: tt.name + ".impersonate"}, obj); !apierrors.IsNotFound(err) {
					t.Errorf("%T %s.impersonate still exists (err=%v)", obj, tt.name, err)
				}
			}
			var sa core.ServiceAccount
			if err := r.Get(ctx, client.ObjectKey{Namespace: common.AddonAgentInstallNamespace, Name: tt.name}, &sa); !apierrors.IsNotFound(err) {
				t.Errorf("ServiceAccount was created (err=%v)", err)
			}
			var got authenticationv1alpha1.Account
			if err := r.Get(ctx, client.ObjectKey{Name: tt.name}, &got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != authenticationv1alpha1.AccountPhaseFailed {
				t.Errorf("phase = %q, want %q", got.Status.Phase, authenticationv1alpha1.AccountPhaseFailed)
			}
		})
	}
}
