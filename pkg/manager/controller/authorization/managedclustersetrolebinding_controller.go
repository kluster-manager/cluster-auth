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
	"fmt"

	authorizationv1alpha1 "github.com/kluster-manager/cluster-auth/apis/authorization/v1alpha1"
	"github.com/kluster-manager/cluster-auth/pkg/common"

	strmod "gomodules.xyz/x/strings"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	cu "kmodules.xyz/client-go/client"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	clusterv1beta2 "open-cluster-management.io/api/cluster/v1beta2"
	clustersdkv1beta2 "open-cluster-management.io/sdk-go/pkg/apis/cluster/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// ManagedClusterSetRoleBindingReconciler reconciles a ManagedClusterSetRoleBinding object
type ManagedClusterSetRoleBindingReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the ManagedClusterSetRoleBinding object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.16.3/pkg/reconcile
func (r *ManagedClusterSetRoleBindingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Start reconciling")

	managedCSRB := &authorizationv1alpha1.ManagedClusterSetRoleBinding{}
	err := r.Get(ctx, req.NamespacedName, managedCSRB)
	if err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	// Check if the managedCRB is marked for deletion
	if managedCSRB.GetDeletionTimestamp() != nil {
		if controllerutil.ContainsFinalizer(managedCSRB, common.HubAuthorizationFinalizer) {
			// Perform cleanup logic, e.g., delete related resources
			if err := r.deleteAssociatedResources(managedCSRB); err != nil {
				return reconcile.Result{}, err
			}
			// Remove the finalizer
			controllerutil.RemoveFinalizer(managedCSRB, common.HubAuthorizationFinalizer)
			if err := r.Update(context.TODO(), managedCSRB); err != nil {
				return reconcile.Result{}, err
			}
		}
		return reconcile.Result{}, nil
	}

	// Add finalizer if not present
	if err := r.addFinalizerIfNeeded(managedCSRB); err != nil {
		return reconcile.Result{}, err
	}

	var managedClusterSet clusterv1beta2.ManagedClusterSet
	err = r.Get(ctx, types.NamespacedName{Name: managedCSRB.ClusterSetRef.Name}, &managedClusterSet)
	if err != nil {
		return reconcile.Result{}, err
	}

	sel, err := clustersdkv1beta2.BuildClusterSelector(&managedClusterSet)
	if err != nil {
		return reconcile.Result{}, err
	}
	var clusters clusterv1.ManagedClusterList
	err = r.List(ctx, &clusters, client.MatchingLabelsSelector{Selector: sel})
	if err != nil {
		return reconcile.Result{}, err
	}

	if managedClusterSet.Name == "global" {
		if err = r.List(ctx, &clusters); err != nil {
			return reconcile.Result{}, err
		}
	}

	clusterNameList := make([]string, 0, len(clusters.Items))
	fanoutLabel, hasFanoutLabel := fanoutLabelValue(managedCSRB)
	// create managedClusterRoleBinding for every cluster of this clusterSet
	for _, cluster := range clusters.Items {
		clusterNameList = append(clusterNameList, cluster.Name)
		mcrbLabels := make(map[string]string, len(managedCSRB.Labels)+1)
		for k, v := range managedCSRB.Labels {
			mcrbLabels[k] = v
		}
		if hasFanoutLabel {
			mcrbLabels[common.FanoutOfLabel] = fanoutLabel
		}
		managedCRB := &authorizationv1alpha1.ManagedClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fanoutName(managedCSRB, cluster.Name),
				Namespace: cluster.Name,
				Labels:    mcrbLabels,
			},
			Subjects: managedCSRB.Subjects,
			RoleRef:  authorizationv1alpha1.ClusterRoleRef(managedCSRB.RoleRef),
		}

		_, err = cu.CreateOrPatch(context.Background(), r.Client, managedCRB, func(obj client.Object, createOp bool) client.Object {
			in := obj.(*authorizationv1alpha1.ManagedClusterRoleBinding)
			in.Subjects = managedCRB.Subjects
			in.RoleRef = managedCRB.RoleRef
			if hasFanoutLabel {
				// fan-outs created before this label existed get it on their next reconcile
				if in.Labels == nil {
					in.Labels = map[string]string{}
				}
				in.Labels[common.FanoutOfLabel] = fanoutLabel
			}
			return in
		})
		if err != nil {
			return reconcile.Result{}, err
		}
	}

	fanouts, err := r.listFanouts(ctx, managedCSRB)
	if err != nil {
		return reconcile.Result{}, err
	}

	for i := range fanouts {
		if !strmod.Contains(clusterNameList, fanouts[i].Namespace) {
			if err = r.Delete(ctx, &fanouts[i]); client.IgnoreNotFound(err) != nil {
				return reconcile.Result{}, err
			}
		}
	}

	return reconcile.Result{}, nil
}

// AddFinalizerIfNeeded adds a finalizer to the CRD instance if it doesn't already have one
func (r *ManagedClusterSetRoleBindingReconciler) addFinalizerIfNeeded(managedCSRB *authorizationv1alpha1.ManagedClusterSetRoleBinding) error {
	if !controllerutil.ContainsFinalizer(managedCSRB, common.HubAuthorizationFinalizer) {
		controllerutil.AddFinalizer(managedCSRB, common.HubAuthorizationFinalizer)
		if err := r.Update(context.TODO(), managedCSRB); err != nil {
			return err
		}
	}
	return nil
}

func (r *ManagedClusterSetRoleBindingReconciler) deleteAssociatedResources(managedCSRB *authorizationv1alpha1.ManagedClusterSetRoleBinding) error {
	fanouts, err := r.listFanouts(context.TODO(), managedCSRB)
	if err != nil {
		return err
	}
	for i := range fanouts {
		if err := r.Delete(context.TODO(), &fanouts[i]); client.IgnoreNotFound(err) != nil {
			return err
		}
	}

	return nil
}

// fanoutName is the name of the ManagedClusterRoleBinding created for managedCSRB in the namespace
// of cluster clusterName.
func fanoutName(managedCSRB *authorizationv1alpha1.ManagedClusterSetRoleBinding, clusterName string) string {
	return fmt.Sprintf("%s-%s", managedCSRB.Name, clusterName)
}

// fanoutLabelValue returns the value of the FanoutOfLabel for managedCSRB, and false when its name is
// too long to be a label value.
func fanoutLabelValue(managedCSRB *authorizationv1alpha1.ManagedClusterSetRoleBinding) (string, bool) {
	if len(validation.IsValidLabelValue(managedCSRB.Name)) > 0 {
		return "", false
	}
	return managedCSRB.Name, true
}

// listFanouts lists the ManagedClusterRoleBindings created for managedCSRB. A ManagedClusterRoleBinding
// is one of them only if it has the fan-out name for its namespace and either carries the
// FanoutOfLabel for managedCSRB or, if it has no FanoutOfLabel (created by an older version), carries
// all of managedCSRB's labels. It never lists with an empty selector, which would match every
// ManagedClusterRoleBinding on the hub.
func (r *ManagedClusterSetRoleBindingReconciler) listFanouts(ctx context.Context, managedCSRB *authorizationv1alpha1.ManagedClusterSetRoleBinding) ([]authorizationv1alpha1.ManagedClusterRoleBinding, error) {
	var candidates []authorizationv1alpha1.ManagedClusterRoleBinding
	if v, ok := fanoutLabelValue(managedCSRB); ok {
		var list authorizationv1alpha1.ManagedClusterRoleBindingList
		if err := r.List(ctx, &list, client.MatchingLabels{common.FanoutOfLabel: v}); err != nil {
			return nil, err
		}
		candidates = append(candidates, list.Items...)
	}
	legacy := labels.SelectorFromSet(managedCSRB.Labels)
	if !legacy.Empty() {
		var list authorizationv1alpha1.ManagedClusterRoleBindingList
		if err := r.List(ctx, &list, client.MatchingLabelsSelector{Selector: legacy}); err != nil {
			return nil, err
		}
		candidates = append(candidates, list.Items...)
	}

	seen := sets.New[types.NamespacedName]()
	fanouts := make([]authorizationv1alpha1.ManagedClusterRoleBinding, 0, len(candidates))
	for _, mcrb := range candidates {
		key := client.ObjectKeyFromObject(&mcrb)
		if seen.Has(key) || mcrb.Name != fanoutName(managedCSRB, mcrb.Namespace) {
			continue
		}
		if v, ok := mcrb.Labels[common.FanoutOfLabel]; ok {
			if v != managedCSRB.Name {
				continue
			}
		} else if legacy.Empty() || !legacy.Matches(labels.Set(mcrb.Labels)) {
			continue
		}
		seen.Insert(key)
		fanouts = append(fanouts, mcrb)
	}
	return fanouts, nil
}

func (r *ManagedClusterSetRoleBindingReconciler) mapManagedClusterSetToManagedClusterSetRoleBindings(ctx context.Context, obj client.Object) []reconcile.Request {
	logger := log.FromContext(ctx)
	managedClusterSet, ok := obj.(*clusterv1beta2.ManagedClusterSet)
	if !ok {
		return nil
	}

	managedCSRBList := &authorizationv1alpha1.ManagedClusterSetRoleBindingList{}
	err := r.List(ctx, managedCSRBList)
	if err != nil {
		logger.Error(err, "Failed to list ManagedClusterSetRoleBinding objects")
		return nil
	}

	var requests []reconcile.Request
	for _, managedCSRB := range managedCSRBList.Items {
		if managedCSRB.ClusterSetRef.Name == managedClusterSet.GetName() {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name: managedCSRB.Name,
				},
			})
			logger.Info("Enqueuing request", "name", managedCSRB.Name)
		}
	}

	return requests
}

// mapManagedClusterToManagedClusterSetRoleBindings enqueues the ManagedClusterSetRoleBindings whose
// ManagedClusterSet selects the ManagedCluster, so that a cluster joining or leaving a set is granted
// or revoked without waiting for a resync. It is called with both the old and the new object on an
// update, so the sets the cluster left are covered as well.
func (r *ManagedClusterSetRoleBindingReconciler) mapManagedClusterToManagedClusterSetRoleBindings(ctx context.Context, obj client.Object) []reconcile.Request {
	logger := log.FromContext(ctx)

	managedCSRBList := &authorizationv1alpha1.ManagedClusterSetRoleBindingList{}
	if err := r.List(ctx, managedCSRBList); err != nil {
		logger.Error(err, "Failed to list ManagedClusterSetRoleBinding objects")
		return nil
	}

	selects := map[string]bool{}
	var requests []reconcile.Request
	for _, managedCSRB := range managedCSRBList.Items {
		setName := managedCSRB.ClusterSetRef.Name
		match, found := selects[setName]
		if !found {
			match = r.clusterSetSelects(ctx, setName, obj)
			selects[setName] = match
		}
		if match {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name: managedCSRB.Name,
				},
			})
		}
	}
	return requests
}

// clusterSetSelects reports whether the ManagedClusterSet setName selects cluster. If that cannot be
// decided, it reports true, so that the ManagedClusterSetRoleBinding is reconciled anyway.
func (r *ManagedClusterSetRoleBindingReconciler) clusterSetSelects(ctx context.Context, setName string, cluster client.Object) bool {
	if setName == "global" {
		return true
	}
	var managedClusterSet clusterv1beta2.ManagedClusterSet
	if err := r.Get(ctx, types.NamespacedName{Name: setName}, &managedClusterSet); err != nil {
		return !apierrors.IsNotFound(err)
	}
	sel, err := clustersdkv1beta2.BuildClusterSelector(&managedClusterSet)
	if err != nil {
		return true
	}
	return sel.Matches(labels.Set(cluster.GetLabels()))
}

func (r *ManagedClusterSetRoleBindingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&authorizationv1alpha1.ManagedClusterSetRoleBinding{}).
		Watches(
			&clusterv1beta2.ManagedClusterSet{},
			handler.EnqueueRequestsFromMapFunc(r.mapManagedClusterSetToManagedClusterSetRoleBindings),
		).
		Watches(
			&clusterv1.ManagedCluster{},
			handler.EnqueueRequestsFromMapFunc(r.mapManagedClusterToManagedClusterSetRoleBindings),
			builder.WithPredicates(predicate.LabelChangedPredicate{}),
		).
		Complete(r)
}
