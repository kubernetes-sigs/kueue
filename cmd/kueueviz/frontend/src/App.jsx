/*
Copyright 2024 The Kubernetes Authors.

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

import { Route, BrowserRouter as Router, Routes } from "react-router-dom";
import { AuthProvider, RequireAuth } from "./context/AuthContext";
import Navbar from "./components/Navbar";
import AdmissionCheckDetail from "./pages/AdmissionCheckDetail";
import AdmissionChecks from "./pages/AdmissionChecks";
import ClusterQueueDetail from "./pages/ClusterQueueDetail";
import ClusterQueues from "./pages/ClusterQueues";
import CohortDetail from "./pages/CohortDetail";
import Cohorts from "./pages/Cohorts";
import Dashboard from "./pages/Dashboard";
import LocalQueueDetail from "./pages/LocalQueueDetail";
import LocalQueues from "./pages/LocalQueues";
import Login from "./pages/Login";
import ResourceFlavorDetail from "./pages/ResourceFlavorDetail";
import ResourceFlavors from "./pages/ResourceFlavors";
import Topologies from "./pages/Topologies";
import TopologyDetail from "./pages/TopologyDetail";
import WorkloadDetail from "./pages/WorkloadDetail";
import Workloads from "./pages/Workloads";

const App = () => {
  return (
    <Router>
      <AuthProvider>
        <Navbar />
        <Routes>
          <Route path="/login" element={<Login />} />
          <Route
            path="/"
            element={
              <RequireAuth>
                <Dashboard />
              </RequireAuth>
            }
          />
          <Route
            path="/workloads"
            element={
              <RequireAuth>
                <Workloads />
              </RequireAuth>
            }
          />
          <Route
            path="/local-queues"
            element={
              <RequireAuth>
                <LocalQueues />
              </RequireAuth>
            }
          />
          <Route
            path="/cluster-queues"
            element={
              <RequireAuth>
                <ClusterQueues />
              </RequireAuth>
            }
          />
          <Route
            path="/resource-flavors"
            element={
              <RequireAuth>
                <ResourceFlavors />
              </RequireAuth>
            }
          />
          <Route
            path="/cohorts"
            element={
              <RequireAuth>
                <Cohorts />
              </RequireAuth>
            }
          />
          <Route
            path="/topologies"
            element={
              <RequireAuth>
                <Topologies />
              </RequireAuth>
            }
          />
          <Route
            path="/admission-checks"
            element={
              <RequireAuth>
                <AdmissionChecks />
              </RequireAuth>
            }
          />

          <Route
            path="/workload/:namespace/:workloadName"
            element={
              <RequireAuth>
                <WorkloadDetail />
              </RequireAuth>
            }
          />
          <Route
            path="/local-queue/:namespace/:queueName"
            element={
              <RequireAuth>
                <LocalQueueDetail />
              </RequireAuth>
            }
          />
          <Route
            path="/cluster-queue/:clusterQueueName"
            element={
              <RequireAuth>
                <ClusterQueueDetail />
              </RequireAuth>
            }
          />
          <Route
            path="/resource-flavor/:flavorName"
            element={
              <RequireAuth>
                <ResourceFlavorDetail />
              </RequireAuth>
            }
          />
          <Route
            path="/cohort/:cohortName"
            element={
              <RequireAuth>
                <CohortDetail />
              </RequireAuth>
            }
          />
          <Route
            path="/topology/:topologyName"
            element={
              <RequireAuth>
                <TopologyDetail />
              </RequireAuth>
            }
          />
          <Route
            path="/admission-check/:admissionCheckName"
            element={
              <RequireAuth>
                <AdmissionCheckDetail />
              </RequireAuth>
            }
          />
        </Routes>
      </AuthProvider>
    </Router>
  );
};

export default App;
