/*
Copyright The Kubernetes Authors.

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

package constants

// FrameworkName lives here so the pod integration can recognize Deployment-owned
// Pods without importing the deployment package and creating an import cycle.
const FrameworkName = "deployment"

// ReplicaSetControllerUIDIndexKey is the field index key under which the pod
// integration indexes ReplicaSets by the UID of their controlling owner. The
// pod controller and the Deployment drift reconciler use it to scope ReplicaSet
// and pod listings to one Deployment.
const ReplicaSetControllerUIDIndexKey = "metadata.controllerOwnerUID"
