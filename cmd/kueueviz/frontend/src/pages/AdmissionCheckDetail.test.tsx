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

import { afterEach, describe, it, expect, vi } from "vitest";
import "@testing-library/jest-dom/vitest";
import { cleanup, screen } from "@testing-library/react";
import AdmissionCheckDetail from "./AdmissionCheckDetail";
import { mockWebSocket, renderAtRoute } from "../testing/helpers";
import type { AdmissionCheckDetail as AdmissionCheckDetailData } from "../types";

vi.mock("../hooks/useWebSocket", () => ({ default: vi.fn() }));
vi.mock("../components/ViewYamlButton", () => ({
  default: ({ resourceType, resourceName }: { resourceType: string; resourceName: string }) => (
    <span>{`yaml:${resourceType}/${resourceName}`}</span>
  ),
}));

afterEach(cleanup);

type MockResponse = { data: AdmissionCheckDetailData | null; error: string | null };

const renderCheck = (response: MockResponse) => {
  mockWebSocket({ "/ws/admission-check/prov-check": response });
  return renderAtRoute(
    <AdmissionCheckDetail />,
    "/admission-check/:admissionCheckName",
    "/admission-check/prov-check"
  );
};

describe("AdmissionCheckDetail", () => {
  it("shows loading indicator while data belongs to another admission check", () => {
    renderCheck({
      data: { name: "other-check", spec: {}, status: { conditions: [] }, clusterQueues: [] },
      error: null,
    });

    expect(screen.getByText("Loading...")).toBeInTheDocument();
    expect(screen.getByRole("progressbar")).toBeInTheDocument();
  });

  it("renders controller details, conditions, and cluster queues", () => {
    renderCheck({
      data: {
        name: "prov-check",
        spec: {
          controllerName: "kueue.x-k8s.io/provisioning-request",
          parameters: {
            apiGroup: "kueue.x-k8s.io",
            kind: "ProvisioningRequestConfig",
            name: "prc-1",
          },
        },
        status: {
          conditions: [
            { type: "Active", status: "True", reason: "Active", message: "Check is active" },
          ],
        },
        clusterQueues: [{ name: "cq-a", onFlavors: ["on-demand"] }, { name: "cq-b" }],
        omittedPanels: [],
      },
      error: null,
    });

    expect(
      screen.getByRole("heading", { name: "Admission Check Detail: prov-check" })
    ).toBeInTheDocument();
    expect(screen.getByText(/kueue\.x-k8s\.io\/provisioning-request/)).toBeInTheDocument();
    expect(screen.getByText("Check is active")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "cq-a" })).toHaveAttribute(
      "href",
      "/cluster-queue/cq-a"
    );
    expect(screen.getByRole("link", { name: "on-demand" })).toHaveAttribute(
      "href",
      "/resource-flavor/on-demand"
    );
    expect(screen.getByText("All flavors")).toBeInTheDocument();
  });

  it("shows permission notice when clusterQueues panel is omitted", () => {
    renderCheck({
      data: {
        name: "prov-check",
        spec: { controllerName: "kueue.x-k8s.io/multikueue" },
        status: { conditions: [] },
        clusterQueues: [],
        omittedPanels: ["clusterQueues"],
      },
      error: null,
    });

    expect(
      screen.getByText("Cluster queues list unavailable due to permissions.")
    ).toBeInTheDocument();
  });
});
