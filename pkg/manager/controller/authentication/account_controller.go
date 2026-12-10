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
	"fmt"
	"strings"

	authenticationv1alpha1 "github.com/kluster-manager/cluster-auth/apis/authentication/v1alpha1"
	"github.com/kluster-manager/cluster-auth/pkg/common"
	"github.com/kluster-manager/cluster-auth/pkg/utils"

	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kmapi "kmodules.xyz/client-go/api/v1"
	cu "kmodules.xyz/client-go/client"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type AccountReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

func (r *AccountReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Start reconciling...")

	acc := &authenticationv1alpha1.Account{}
	err := r.Get(ctx, req.NamespacedName, acc)
	if err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	// Update status to InProgress only if not already set
	if acc.Status.Phase == "" {
		acc.Status.Phase = authenticationv1alpha1.AccountPhaseInProgress
		setAccountType(acc)
		if err := r.Client.Status().Update(ctx, acc); err != nil {
			return reconcile.Result{}, err
		}
	}
	if err = validateUsername(acc); err != nil {
		// The Account's ServiceAccount may impersonate spec.username, so an Account must not name an
		// identity other than its own. Remove any impersonation grant made for it before.
		if delErr := r.deleteImpersonateClusterRoleAndRoleBinding(ctx, acc); delErr != nil {
			return reconcile.Result{}, delErr
		}
		return reconcile.Result{}, reconcile.TerminalError(r.setStatusFailed(ctx, acc, err))
	}

	if err = r.createServiceAccount(ctx, acc); err != nil {
		return reconcile.Result{}, r.setStatusFailed(ctx, acc, err)
	}

	if err = r.createGatewayClusterRoleBindingForUser(ctx, acc); err != nil {
		return reconcile.Result{}, r.setStatusFailed(ctx, acc, err)
	}

	if err = r.createImpersonateClusterRoleAndRoleBinding(ctx, acc); err != nil {
		return reconcile.Result{}, r.setStatusFailed(ctx, acc, err)
	}

	// Set the status to success after successful reconciliation
	if acc.Status.Phase != authenticationv1alpha1.AccountPhaseCurrent {
		if err := r.setStatusSuccess(ctx, acc, "Reconciliation completed successfully."); err != nil {
			return reconcile.Result{}, err
		}
	}

	return reconcile.Result{}, nil
}

func (r *AccountReconciler) createServiceAccount(ctx context.Context, acc *authenticationv1alpha1.Account) error {
	// create ns to store service-accounts and tokens of accounts
	ns := core.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: common.AddonAgentInstallNamespace,
		},
	}

	_, err := cu.CreateOrPatch(ctx, r.Client, &ns, func(obj client.Object, createOp bool) client.Object {
		in := obj.(*core.Namespace)
		in.ObjectMeta = ns.ObjectMeta
		return in
	})
	if err != nil {
		return err
	}

	// create service-account for user
	sa := core.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      acc.Name,
			Namespace: common.AddonAgentInstallNamespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(acc, authenticationv1alpha1.GroupVersion.WithKind("Account")),
			},
		},
	}

	_, err = cu.CreateOrPatch(ctx, r.Client, &sa, func(obj client.Object, createOp bool) client.Object {
		in := obj.(*core.ServiceAccount)
		in.ObjectMeta = sa.ObjectMeta
		return in
	})
	if err != nil {
		return err
	}

	_, err = cu.GetServiceAccountTokenSecret(r.Client, types.NamespacedName{Name: sa.Name, Namespace: sa.Namespace})
	if err != nil {
		return err
	}

	return nil
}

func (r *AccountReconciler) createGatewayClusterRoleBindingForUser(ctx context.Context, acc *authenticationv1alpha1.Account) error {
	// Determine subject kind based on whether the username contains the service account prefix
	subKind := "User"
	if strings.Contains(acc.Spec.Username, common.ServiceAccountPrefix) {
		subKind = "ServiceAccount"
	}

	sub := []rbac.Subject{
		{
			APIGroup:  "",
			Kind:      subKind,
			Name:      acc.Name,
			Namespace: common.AddonAgentInstallNamespace,
		},
	}

	crb := rbac.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("%s.proxy", acc.Name),
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(acc, authenticationv1alpha1.GroupVersion.WithKind("Account")),
			},
		},
		Subjects: sub,
		RoleRef: rbac.RoleRef{
			APIGroup: rbac.GroupName,
			Kind:     "ClusterRole",
			Name:     common.GatewayProxyClusterRole,
		},
	}

	if strings.Contains(acc.Spec.Username, common.ServiceAccountPrefix) {
		crb.Name = fmt.Sprintf("ace.%s.proxy", acc.Name)
	}

	_, err := cu.CreateOrPatch(ctx, r.Client, &crb, func(obj client.Object, createOp bool) client.Object {
		in := obj.(*rbac.ClusterRoleBinding)
		in.Subjects = crb.Subjects
		in.RoleRef = crb.RoleRef
		return in
	})
	if err != nil {
		return err
	}
	return nil
}

// validateUsername checks that spec.username names the Account's own identity: a User-type Account
// must be named after its username, and that username must have the UserAccountPrefix; a
// ServiceAccount-type Account must have a username of the form system:serviceaccount:<namespace>:<name>.
func validateUsername(acc *authenticationv1alpha1.Account) error {
	if strings.Contains(acc.Spec.Username, common.ServiceAccountPrefix) {
		name, namespace, err := utils.ExtractServiceAccountNameAndNamespace(acc.Spec.Username)
		if err != nil || !strings.HasPrefix(acc.Spec.Username, common.ServiceAccountPrefix) || name == "" || namespace == "" {
			return fmt.Errorf("spec.username %q must be of the form %s<namespace>:<name>", acc.Spec.Username, common.ServiceAccountPrefix)
		}
		return nil
	}
	if acc.Spec.Username != acc.Name || !strings.HasPrefix(acc.Spec.Username, common.UserAccountPrefix) {
		return fmt.Errorf("spec.username %q must be equal to the Account name and start with %q", acc.Spec.Username, common.UserAccountPrefix)
	}
	return nil
}

func (r *AccountReconciler) createImpersonateClusterRoleAndRoleBinding(ctx context.Context, acc *authenticationv1alpha1.Account) error {
	// impersonate clusterRole
	rules := []rbac.PolicyRule{
		{
			APIGroups: []string{"authentication.k8s.io"},
			Resources: []string{"userextras/ace.appscode.com/org-id"},
			Verbs:     []string{"impersonate"},
		},
	}

	sub := []rbac.Subject{
		{
			APIGroup:  "",
			Kind:      "ServiceAccount",
			Name:      acc.Name,
			Namespace: common.AddonAgentInstallNamespace,
		},
	}

	if strings.Contains(acc.Spec.Username, common.ServiceAccountPrefix) {
		name, namespace, err := utils.ExtractServiceAccountNameAndNamespace(acc.Spec.Username)
		if err != nil {
			return err
		}

		// A ServiceAccount is impersonated in its namespace, so the grant is a Role in that namespace.
		// A ClusterRole with resourceNames would allow a ServiceAccount of that name in every namespace.
		if err := r.createImpersonateServiceAccountRoleAndRoleBinding(ctx, acc, namespace, name, sub); err != nil {
			return err
		}
	} else {
		rules = append(rules, rbac.PolicyRule{
			APIGroups:     []string{""},
			Resources:     []string{"users"},
			Verbs:         []string{"impersonate"},
			ResourceNames: []string{acc.Spec.Username},
		})
	}

	cr := rbac.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{
			Name: impersonateName(acc),
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(acc, authenticationv1alpha1.GroupVersion.WithKind("Account")),
			},
		},
		Rules: rules,
	}

	_, err := cu.CreateOrPatch(ctx, r.Client, &cr, func(obj client.Object, createOp bool) client.Object {
		in := obj.(*rbac.ClusterRole)
		in.ObjectMeta = cr.ObjectMeta
		in.Rules = cr.Rules
		return in
	})
	if err != nil {
		return err
	}

	crb := rbac.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: cr.Name, // creating cluster-rolebinding name with the same name of cluster-role
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(acc, authenticationv1alpha1.GroupVersion.WithKind("Account")),
			},
		},
		Subjects: sub,
		RoleRef: rbac.RoleRef{
			APIGroup: rbac.GroupName,
			Kind:     "ClusterRole",
			Name:     cr.Name,
		},
	}

	_, err = cu.CreateOrPatch(context.Background(), r.Client, &crb, func(obj client.Object, createOp bool) client.Object {
		in := obj.(*rbac.ClusterRoleBinding)
		in.ObjectMeta = crb.ObjectMeta
		in.Subjects = crb.Subjects
		in.RoleRef = crb.RoleRef
		return in
	})
	if err != nil {
		return err
	}

	return nil
}

func (r *AccountReconciler) createImpersonateServiceAccountRoleAndRoleBinding(ctx context.Context, acc *authenticationv1alpha1.Account, namespace, name string, sub []rbac.Subject) error {
	role := rbac.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      impersonateName(acc),
			Namespace: namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(acc, authenticationv1alpha1.GroupVersion.WithKind("Account")),
			},
		},
		Rules: []rbac.PolicyRule{
			{
				APIGroups:     []string{""},
				Resources:     []string{"serviceaccounts"},
				Verbs:         []string{"impersonate"},
				ResourceNames: []string{name},
			},
		},
	}

	_, err := cu.CreateOrPatch(ctx, r.Client, &role, func(obj client.Object, createOp bool) client.Object {
		in := obj.(*rbac.Role)
		in.ObjectMeta = role.ObjectMeta
		in.Rules = role.Rules
		return in
	})
	if err != nil {
		return err
	}

	rb := rbac.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      role.Name,
			Namespace: namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(acc, authenticationv1alpha1.GroupVersion.WithKind("Account")),
			},
		},
		Subjects: sub,
		RoleRef: rbac.RoleRef{
			APIGroup: rbac.GroupName,
			Kind:     "Role",
			Name:     role.Name,
		},
	}

	_, err = cu.CreateOrPatch(ctx, r.Client, &rb, func(obj client.Object, createOp bool) client.Object {
		in := obj.(*rbac.RoleBinding)
		in.ObjectMeta = rb.ObjectMeta
		in.Subjects = rb.Subjects
		in.RoleRef = rb.RoleRef
		return in
	})
	return err
}

// deleteImpersonateClusterRoleAndRoleBinding deletes the impersonation ClusterRole and
// ClusterRoleBinding of acc, if acc controls them.
func (r *AccountReconciler) deleteImpersonateClusterRoleAndRoleBinding(ctx context.Context, acc *authenticationv1alpha1.Account) error {
	for _, obj := range []client.Object{&rbac.ClusterRoleBinding{}, &rbac.ClusterRole{}} {
		if err := r.Get(ctx, client.ObjectKey{Name: impersonateName(acc)}, obj); err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			return err
		}
		if !metav1.IsControlledBy(obj, acc) {
			continue
		}
		if err := r.Delete(ctx, obj); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func impersonateName(acc *authenticationv1alpha1.Account) string {
	return fmt.Sprintf("%s.impersonate", acc.Name)
}

// updateConditions adds or updates a condition in the conditions array.
func (r *AccountReconciler) updateConditions(conditions []kmapi.Condition, conditionType kmapi.ConditionType, message string) []kmapi.Condition {
	now := metav1.Now()
	for i, condition := range conditions {
		if condition.Type == conditionType {
			conditions[i].Status = metav1.ConditionStatus(core.ConditionTrue)
			conditions[i].LastTransitionTime = now
			conditions[i].Message = message
			return conditions
		}
	}

	return append(conditions, kmapi.Condition{
		Type:               conditionType,
		Status:             metav1.ConditionStatus(core.ConditionTrue),
		LastTransitionTime: now,
		Reason:             string(conditionType),
		Message:            message,
	})
}

func (r *AccountReconciler) setStatusFailed(ctx context.Context, acc *authenticationv1alpha1.Account, err error) error {
	// Re-fetch the latest version of the Account object
	if err := r.Get(ctx, client.ObjectKeyFromObject(acc), acc); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("failed to get latest account object: %w", err)
	}

	acc.Status.Phase = authenticationv1alpha1.AccountPhaseFailed
	setAccountType(acc)

	acc.Status.Conditions = r.updateConditions(acc.Status.Conditions, "ReconciliationFailed", err.Error())
	if updateErr := r.Client.Status().Update(ctx, acc); updateErr != nil {
		return fmt.Errorf("failed to update status to Failed: %w", updateErr)
	}
	return err
}

func (r *AccountReconciler) setStatusSuccess(ctx context.Context, acc *authenticationv1alpha1.Account, message string) error {
	// Re-fetch the latest version of the Account object
	if err := r.Get(ctx, client.ObjectKeyFromObject(acc), acc); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("failed to get latest account object: %w", err)
	}

	acc.Status.Phase = authenticationv1alpha1.AccountPhaseCurrent
	acc.Status.Conditions = r.updateConditions(acc.Status.Conditions, "ReconciliationSuccessful", message)
	setAccountType(acc)
	acc.Status.ServiceAccountRef = &core.LocalObjectReference{
		Name: acc.Name,
	}

	// Update or add a successful condition
	acc.Status.Conditions = r.updateConditions(acc.Status.Conditions, "ReconciliationSuccessful", message)
	if updateErr := r.Client.Status().Update(ctx, acc); updateErr != nil {
		return fmt.Errorf("failed to update status to Current: %w", updateErr)
	}
	return nil
}

func setAccountType(acc *authenticationv1alpha1.Account) {
	if strings.Contains(acc.Spec.Username, common.ServiceAccountPrefix) {
		acc.Status.Type = authenticationv1alpha1.AccountTypeServiceAccount
	} else {
		acc.Status.Type = authenticationv1alpha1.AccountTypeUser
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *AccountReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&authenticationv1alpha1.Account{}).
		Complete(r)
}
