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

package controller

import (
	"context"
	"testing"

	authzv1alpah1 "github.com/kluster-manager/cluster-auth/apis/authorization/v1alpha1"
	"github.com/kluster-manager/cluster-auth/pkg/common"

	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testCluster = "spoke-1"

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := rbac.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := authzv1alpah1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

// deletingMCRB returns MCRB "b1" with a deletion timestamp and the agent's finalizer.
func deletingMCRB(lbls map[string]string, namespaces ...string) *authzv1alpah1.ManagedClusterRoleBinding {
	now := metav1.Now()
	return &authzv1alpah1.ManagedClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "b1",
			Namespace:         testCluster,
			Labels:            lbls,
			Finalizers:        []string{common.SpokeAuthorizationFinalizer},
			DeletionTimestamp: &now,
		},
		Subjects: []authzv1alpah1.Subject{{APIGroup: rbac.GroupName, Kind: rbac.UserKind, Name: "ace.user.1"}},
		RoleRef:  authzv1alpah1.ClusterRoleRef{APIGroup: rbac.GroupName, Kind: "ClusterRole", Name: "admin", Namespaces: namespaces},
	}
}

func crb(name string, lbls map[string]string) *rbac.ClusterRoleBinding {
	return &rbac.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: lbls},
		RoleRef:    rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
	}
}

func rb(ns, name string, lbls map[string]string) *rbac.RoleBinding {
	return &rbac.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: lbls},
		RoleRef:    rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "ClusterRole", Name: "admin"},
	}
}

func cr(name string, lbls map[string]string) *rbac.ClusterRole {
	return &rbac.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: lbls}}
}

func exists(t *testing.T, c client.Client, obj client.Object, ns, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, obj)
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

func TestDeleteAssociatedResources(t *testing.T) {
	userLabels := map[string]string{
		common.UserAuthLabel:                   "ace.user.1",
		"authentication.k8s.appscode.com/mcrb": "b1",
	}
	sameUser := map[string]string{
		common.UserAuthLabel:                   "ace.user.1",
		"authentication.k8s.appscode.com/mcrb": "b2",
	}

	tests := []struct {
		name     string
		mcrb     *authzv1alpah1.ManagedClusterRoleBinding
		spoke    []client.Object
		wantGone []client.Object
		wantKept []client.Object
	}{
		{
			name: "no labels: only the binding named after the MCRB is deleted",
			mcrb: deletingMCRB(nil),
			spoke: []client.Object{
				crb("b1", nil),
				crb("cluster-admin", nil),
				crb("other", userLabels),
				cr("admin", nil),
				rb("kube-system", "system:controller:bootstrap-signer", nil),
			},
			wantGone: []client.Object{crb("b1", nil)},
			wantKept: []client.Object{
				crb("cluster-admin", nil),
				crb("other", userLabels),
				cr("admin", nil),
				rb("kube-system", "system:controller:bootstrap-signer", nil),
			},
		},
		{
			name: "no labels, namespaced: only RoleBindings named after the MCRB in roleRef.namespaces",
			mcrb: deletingMCRB(nil, "ns1"),
			spoke: []client.Object{
				rb("ns1", "b1", nil),
				rb("ns1", "other", nil),
				rb("ns2", "b1", nil),
				crb("cluster-admin", nil),
			},
			wantGone: []client.Object{rb("ns1", "b1", nil)},
			wantKept: []client.Object{rb("ns1", "other", nil), rb("ns2", "b1", nil), crb("cluster-admin", nil)},
		},
		{
			name: "labels: bindings named after the MCRB with its labels, also in a namespace no longer listed",
			mcrb: deletingMCRB(userLabels, "ns1"),
			spoke: []client.Object{
				rb("ns1", "b1", userLabels),
				rb("ns2", "b1", userLabels), // left from an earlier roleRef.namespaces
				rb("ns1", "b2", sameUser),
				rb("ns3", "b1", nil), // same name, not ours
				crb("b1", userLabels),
				crb("b2", sameUser),
				cr("b1", userLabels),
			},
			wantGone: []client.Object{rb("ns1", "b1", nil), rb("ns2", "b1", nil), crb("b1", nil)},
			wantKept: []client.Object{rb("ns1", "b2", nil), rb("ns3", "b1", nil), crb("b2", nil), cr("b1", nil)},
		},
		{
			name: "labels: a binding with the MCRB's name but not its labels is kept",
			mcrb: deletingMCRB(userLabels),
			spoke: []client.Object{
				crb("b1", map[string]string{common.UserAuthLabel: "ace.user.2"}),
			},
			wantKept: []client.Object{crb("b1", nil)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := testScheme(t)
			hub := fake.NewClientBuilder().WithScheme(s).WithObjects(tt.mcrb).Build()
			spoke := fake.NewClientBuilder().WithScheme(s).WithObjects(tt.spoke...).Build()
			r := &ManagedClusterRoleBindingReconciler{HubClient: hub, SpokeClient: spoke}

			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tt.mcrb)})
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}

			for _, o := range tt.wantGone {
				obj := o.DeepCopyObject().(client.Object)
				if exists(t, spoke, obj, o.GetNamespace(), o.GetName()) {
					t.Errorf("%T %s/%s was not deleted", o, o.GetNamespace(), o.GetName())
				}
			}
			for _, o := range tt.wantKept {
				obj := o.DeepCopyObject().(client.Object)
				if !exists(t, spoke, obj, o.GetNamespace(), o.GetName()) {
					t.Errorf("%T %s/%s was deleted", o, o.GetNamespace(), o.GetName())
				}
			}
			if exists(t, hub, &authzv1alpah1.ManagedClusterRoleBinding{}, tt.mcrb.Namespace, tt.mcrb.Name) {
				t.Errorf("finalizer was not removed from the ManagedClusterRoleBinding")
			}
		})
	}
}
