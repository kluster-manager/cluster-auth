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

package authorization

import (
	"context"
	"sort"
	"strings"
	"testing"

	authorizationv1alpha1 "github.com/kluster-manager/cluster-auth/apis/authorization/v1alpha1"
	"github.com/kluster-manager/cluster-auth/pkg/common"

	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	clusterv1beta2 "open-cluster-management.io/api/cluster/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newReconciler(t *testing.T, objs ...client.Object) *ManagedClusterSetRoleBindingReconciler {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{authorizationv1alpha1.AddToScheme, clusterv1.Install, clusterv1beta2.Install} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return &ManagedClusterSetRoleBindingReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(),
		Scheme: s,
	}
}

func clusterSet(name string) *clusterv1beta2.ManagedClusterSet {
	return &clusterv1beta2.ManagedClusterSet{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func cluster(name, set string) *clusterv1.ManagedCluster {
	return &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{
		Name:   name,
		Labels: map[string]string{clusterv1beta2.ClusterSetLabel: set},
	}}
}

func mcsrb(name, set string, lbls map[string]string) *authorizationv1alpha1.ManagedClusterSetRoleBinding {
	return &authorizationv1alpha1.ManagedClusterSetRoleBinding{
		ObjectMeta:    metav1.ObjectMeta{Name: name, Labels: lbls},
		Subjects:      []authorizationv1alpha1.Subject{{APIGroup: rbac.GroupName, Kind: rbac.UserKind, Name: "ace.user.1"}},
		ClusterSetRef: authorizationv1alpha1.ClusterSetRef{Name: set},
		RoleRef:       authorizationv1alpha1.ClusterSetRoleRef{APIGroup: rbac.GroupName, Kind: "ClusterRole", Name: "admin"},
	}
}

func mcrb(ns, name string, lbls map[string]string) *authorizationv1alpha1.ManagedClusterRoleBinding {
	return &authorizationv1alpha1.ManagedClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: lbls},
		RoleRef:    authorizationv1alpha1.ClusterRoleRef{APIGroup: rbac.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
	}
}

// mcrbs returns "<namespace>/<name>" of every ManagedClusterRoleBinding, sorted.
func mcrbs(t *testing.T, c client.Client) []string {
	t.Helper()
	var list authorizationv1alpha1.ManagedClusterRoleBindingList
	if err := c.List(context.Background(), &list); err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(list.Items))
	for _, b := range list.Items {
		out = append(out, b.Namespace+"/"+b.Name)
	}
	sort.Strings(out)
	return out
}

func reconcileMCSRB(t *testing.T, r *ManagedClusterSetRoleBindingReconciler, name string) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
}

func TestReconcileDoesNotPruneWithEmptySelector(t *testing.T) {
	// An MCSRB without labels must not prune ManagedClusterRoleBindings it did not create.
	r := newReconciler(t,
		clusterSet("set-a"), cluster("c1", "set-a"), cluster("c2", "set-b"),
		mcsrb("b", "set-a", nil),
		mcrb("c1", "ace.user.4.aaaaa", nil),
		mcrb("c2", "ace.user.4.bbbbb", map[string]string{common.UserAuthLabel: "ace.user.4"}),
	)
	reconcileMCSRB(t, r, "b")

	want := []string{"c1/ace.user.4.aaaaa", "c1/b-c1", "c2/ace.user.4.bbbbb"}
	if got := mcrbs(t, r.Client); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("ManagedClusterRoleBindings = %v, want %v", got, want)
	}

	var fanout authorizationv1alpha1.ManagedClusterRoleBinding
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: "c1", Name: "b-c1"}, &fanout); err != nil {
		t.Fatal(err)
	}
	if fanout.Labels[common.FanoutOfLabel] != "b" {
		t.Errorf("fan-out labels = %v, want %s=b", fanout.Labels, common.FanoutOfLabel)
	}
}

func TestReconcilePrunesOwnFanouts(t *testing.T) {
	lbls := map[string]string{common.UserAuthLabel: "ace.user.4", "authentication.k8s.appscode.com/mcsrb": "b"}
	withFanout := map[string]string{common.UserAuthLabel: "ace.user.4", "authentication.k8s.appscode.com/mcsrb": "b", common.FanoutOfLabel: "b"}
	r := newReconciler(t,
		clusterSet("set-a"), cluster("c1", "set-a"), cluster("c2", "set-b"), cluster("c3", "set-b"),
		mcsrb("b", "set-a", lbls),
		mcrb("c1", "b-c1", lbls),             // member, created before the fan-out label existed
		mcrb("c2", "b-c2", withFanout),       // c2 left the set
		mcrb("c3", "b-c3", lbls),             // c3 left the set, created before the fan-out label existed
		mcrb("c2", "ace.user.4.aaaaa", lbls), // same labels, not a fan-out of b
		mcrb("c3", "b-c3x", withFanout),      // fan-out label, but not the fan-out name
	)
	reconcileMCSRB(t, r, "b")

	want := []string{"c1/b-c1", "c2/ace.user.4.aaaaa", "c3/b-c3x"}
	if got := mcrbs(t, r.Client); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("ManagedClusterRoleBindings = %v, want %v", got, want)
	}
	var fanout authorizationv1alpha1.ManagedClusterRoleBinding
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: "c1", Name: "b-c1"}, &fanout); err != nil {
		t.Fatal(err)
	}
	if fanout.Labels[common.FanoutOfLabel] != "b" {
		t.Errorf("existing fan-out did not get the label: %v", fanout.Labels)
	}
}

func TestFinalizerDeletesOnlyOwnFanouts(t *testing.T) {
	for _, lbls := range []map[string]string{nil, {common.UserAuthLabel: "ace.user.4"}} {
		b := mcsrb("b", "set-a", lbls)
		now := metav1.Now()
		b.DeletionTimestamp = &now
		b.Finalizers = []string{common.HubAuthorizationFinalizer}
		r := newReconciler(t,
			clusterSet("set-a"), cluster("c1", "set-a"),
			b,
			mcrb("c1", "b-c1", map[string]string{common.FanoutOfLabel: "b"}),
			mcrb("c1", "ace.user.4.aaaaa", lbls),
			mcrb("c2", "ace.user.5.bbbbb", nil),
		)
		reconcileMCSRB(t, r, "b")

		want := []string{"c1/ace.user.4.aaaaa", "c2/ace.user.5.bbbbb"}
		if got := mcrbs(t, r.Client); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("labels %v: ManagedClusterRoleBindings = %v, want %v", lbls, got, want)
		}
		err := r.Get(context.Background(), types.NamespacedName{Name: "b"}, &authorizationv1alpha1.ManagedClusterSetRoleBinding{})
		if !apierrors.IsNotFound(err) {
			t.Errorf("labels %v: ManagedClusterSetRoleBinding not deleted: %v", lbls, err)
		}
	}
}

func TestMapManagedClusterToManagedClusterSetRoleBindings(t *testing.T) {
	r := newReconciler(t,
		clusterSet("set-a"), clusterSet("set-b"),
		mcsrb("on-a", "set-a", nil),
		mcsrb("on-b", "set-b", nil),
		mcsrb("on-global", "global", nil),
		mcsrb("on-missing", "no-such-set", nil),
	)
	names := func(c *clusterv1.ManagedCluster) string {
		reqs := r.mapManagedClusterToManagedClusterSetRoleBindings(context.Background(), c)
		out := make([]string, 0, len(reqs))
		for _, req := range reqs {
			out = append(out, req.Name)
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}

	if got, want := names(cluster("c1", "set-a")), "on-a,on-global"; got != want {
		t.Errorf("cluster in set-a: enqueued %q, want %q", got, want)
	}
	if got, want := names(cluster("c1", "set-b")), "on-b,on-global"; got != want {
		t.Errorf("cluster in set-b: enqueued %q, want %q", got, want)
	}
}

func TestClusterLeavingSetIsRevoked(t *testing.T) {
	c1 := cluster("c1", "set-a")
	r := newReconciler(t, clusterSet("set-a"), clusterSet("set-b"), c1, mcsrb("b", "set-a", nil))
	reconcileMCSRB(t, r, "b")
	if got := mcrbs(t, r.Client); strings.Join(got, ",") != "c1/b-c1" {
		t.Fatalf("after grant: %v", got)
	}

	// c1 moves to set-b: the old object maps to b, which then prunes the fan-out.
	old := c1.DeepCopy()
	c1.Labels[clusterv1beta2.ClusterSetLabel] = "set-b"
	if err := r.Update(context.Background(), c1); err != nil {
		t.Fatal(err)
	}
	reqs := r.mapManagedClusterToManagedClusterSetRoleBindings(context.Background(), old)
	if len(reqs) != 1 || reqs[0].Name != "b" {
		t.Fatalf("old object enqueued %v, want [b]", reqs)
	}
	reconcileMCSRB(t, r, reqs[0].Name)
	if got := mcrbs(t, r.Client); len(got) != 0 {
		t.Fatalf("after leaving the set: %v, want none", got)
	}
}
