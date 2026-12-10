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

package common

const (
	AddonName                   = "cluster-auth"
	AgentName                   = "cluster-auth"
	AddonAgentInstallNamespace  = "open-cluster-management-" + AddonName
	AgentManifestsDir           = "agent-manifests/" + AddonName
	GatewayProxyClusterRole     = "open-cluster-management:cluster-gateway:proxy"
	HubKubeconfigSecretName     = "cluster-auth-hub-kubeconfig"
	HubAuthorizationFinalizer   = "authorization.hub.appscode.com"
	SpokeAuthorizationFinalizer = "authorization.spoke.appscode.com"
	UserAuthLabel               = "authentication.k8s.appscode.com/user"
	HubOwnerLabel               = "authentication.k8s.appscode.com/hub-owner"
	HubClusterIdLabel           = "cluster.k8s.appscode.com/cluster-id"
	// FanoutOfLabel is set on each ManagedClusterRoleBinding created for a ManagedClusterSetRoleBinding,
	// to the name of that ManagedClusterSetRoleBinding.
	FanoutOfLabel = "authorization.k8s.appscode.com/fanout-of"

	ServiceAccountPrefix = "system:serviceaccount:"
)
