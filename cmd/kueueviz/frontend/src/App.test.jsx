// @vitest-environment jsdom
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

import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import "@testing-library/jest-dom/vitest";
import { cleanup, configure, render, screen } from "@testing-library/react";
import App from "./App";

// Every page is covered by its own tests. Replace them with markers so that
// this file only verifies the routing and the authentication guard.
vi.mock("./pages/Dashboard", () => ({ default: () => <div>page:dashboard</div> }));
vi.mock("./pages/Workloads", () => ({ default: () => <div>page:workloads</div> }));
vi.mock("./pages/LocalQueues", () => ({ default: () => <div>page:local-queues</div> }));
vi.mock("./pages/ClusterQueues", () => ({ default: () => <div>page:cluster-queues</div> }));
vi.mock("./pages/ResourceFlavors", () => ({ default: () => <div>page:resource-flavors</div> }));
vi.mock("./pages/Cohorts", () => ({ default: () => <div>page:cohorts</div> }));
vi.mock("./pages/WorkloadDetail", () => ({ default: () => <div>page:workload-detail</div> }));
vi.mock("./pages/LocalQueueDetail", () => ({ default: () => <div>page:local-queue-detail</div> }));
vi.mock("./pages/ClusterQueueDetail", () => ({
  default: () => <div>page:cluster-queue-detail</div>,
}));
vi.mock("./pages/ResourceFlavorDetail", () => ({
  default: () => <div>page:resource-flavor-detail</div>,
}));
vi.mock("./pages/CohortDetail", () => ({ default: () => <div>page:cohort-detail</div> }));
vi.mock("./pages/Topologies", () => ({ default: () => <div>page:topologies</div> }));
vi.mock("./pages/TopologyDetail", () => ({ default: () => <div>page:topology-detail</div> }));
vi.mock("./pages/AdmissionChecks", () => ({ default: () => <div>page:admission-checks</div> }));
vi.mock("./pages/AdmissionCheckDetail", () => ({
  default: () => <div>page:admission-check-detail</div>,
}));
vi.mock("./pages/Login", () => ({ default: () => <div>page:login</div> }));

vi.mock("./utils/urlHelper", () => ({ getBackendHttpUrl: () => "http://backend" }));

const mockAuthMode = (authMode) => {
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue({ json: () => Promise.resolve({ authMode }) }));
};

// The auth status fetch and the redirect to the login page can take longer
// than the default 1s on a busy CI runner.
configure({ asyncUtilTimeout: 3000 });

const renderAt = (path) => {
  window.history.pushState({}, "", path);
  return render(<App />);
};

beforeEach(() => {
  sessionStorage.clear();
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("App routes without authentication", () => {
  beforeEach(() => mockAuthMode("Disabled"));

  it.each([
    ["/", "page:dashboard"],
    ["/workloads", "page:workloads"],
    ["/local-queues", "page:local-queues"],
    ["/cluster-queues", "page:cluster-queues"],
    ["/resource-flavors", "page:resource-flavors"],
    ["/cohorts", "page:cohorts"],
    ["/workload/ns/wl", "page:workload-detail"],
    ["/local-queue/ns/lq", "page:local-queue-detail"],
    ["/cluster-queue/cq", "page:cluster-queue-detail"],
    ["/resource-flavor/rf", "page:resource-flavor-detail"],
    ["/cohort/co", "page:cohort-detail"],
    ["/topologies", "page:topologies"],
    ["/topology/topo-1", "page:topology-detail"],
    ["/admission-checks", "page:admission-checks"],
    ["/admission-check/ac-1", "page:admission-check-detail"],
  ])("routes %s to %s", async (path, page) => {
    renderAt(path);

    expect(await screen.findByText(page)).toBeInTheDocument();
  });

  it("shows the navigation bar on every page", async () => {
    renderAt("/workloads");

    await screen.findByText("page:workloads");
    expect(screen.getByRole("img", { name: "KueueViz Logo" })).toBeInTheDocument();
  });

  it("renders nothing for an unknown path", async () => {
    renderAt("/no/such/page");

    expect(await screen.findByRole("img", { name: "KueueViz Logo" })).toBeInTheDocument();
    expect(screen.queryByText(/^page:/)).not.toBeInTheDocument();
  });
});

describe("App routes with authentication", () => {
  beforeEach(() => mockAuthMode("Required"));

  it("shows the login page without requiring a token", async () => {
    renderAt("/login");

    expect(await screen.findByText("page:login")).toBeInTheDocument();
  });

  it.each(["/", "/workloads", "/cohort/co"])(
    "redirects %s to the login page without a token",
    async (path) => {
      renderAt(path);

      expect(await screen.findByText("page:login")).toBeInTheDocument();
      expect(window.location.pathname).toBe("/login");
      expect(screen.queryByText(/^page:(?!login$)/)).not.toBeInTheDocument();
    }
  );

  it("shows the page and the logout button with a token", async () => {
    sessionStorage.setItem("kueueviz_token", "tok");

    renderAt("/workloads");

    expect(await screen.findByText("page:workloads")).toBeInTheDocument();
    // jsdom defaults to 1024px, below MUI's lg breakpoint (1200px).
    expect(screen.getByRole("button", { name: "Logout", hidden: true })).toBeInTheDocument();
  });
});
