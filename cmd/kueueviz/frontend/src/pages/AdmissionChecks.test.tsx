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
import { cleanup, screen, within } from "@testing-library/react";
import AdmissionChecks from "./AdmissionChecks";
import { mockWebSocket, renderWithRouter } from "../testing/helpers";
import type { AdmissionCheck } from "../types";

vi.mock("../hooks/useWebSocket", () => ({ default: vi.fn() }));
vi.mock("../components/ViewYamlButton", () => ({
  default: ({ resourceType, resourceName }: { resourceType: string; resourceName: string }) => (
    <span>{`yaml:${resourceType}/${resourceName}`}</span>
  ),
}));

afterEach(cleanup);

type MockResponse = { data: AdmissionCheck[] | null; error: string | null };

const renderPage = (response: MockResponse) => {
  mockWebSocket({ "/ws/admission-checks": response });
  return renderWithRouter(<AdmissionChecks />);
};

describe("AdmissionChecks", () => {
  it("lists admission checks sorted by name with controller, parameters, and status", () => {
    renderPage({
      data: [
        {
          name: "z-check",
          spec: { controllerName: "kueue.x-k8s.io/multikueue" },
          status: {
            conditions: [{ type: "Active", status: "False", reason: "", message: "" }],
          },
        },
        {
          name: "a-check",
          spec: {
            controllerName: "kueue.x-k8s.io/provisioning-request",
            parameters: {
              apiGroup: "kueue.x-k8s.io",
              kind: "ProvisioningRequestConfig",
              name: "prc-1",
            },
          },
          status: {
            conditions: [{ type: "Active", status: "True", reason: "", message: "" }],
          },
        },
      ],
      error: null,
    });

    const links = screen.getAllByRole("link");
    expect(links.map((link) => link.textContent)).toEqual(["a-check", "z-check"]);
    const firstLink = links[0];
    if (!firstLink) {
      throw new Error("expected admission check link");
    }
    expect(firstLink).toHaveAttribute("href", "/admission-check/a-check");

    const row = firstLink.closest("tr");
    if (!row) {
      throw new Error("expected admission check table row");
    }
    expect(within(row).getByText("kueue.x-k8s.io/provisioning-request")).toBeInTheDocument();
    expect(
      within(row).getByText("ProvisioningRequestConfig (kueue.x-k8s.io): prc-1")
    ).toBeInTheDocument();
    expect(within(row).getByText("True")).toBeInTheDocument();
    expect(within(row).getByText("yaml:admissioncheck/a-check")).toBeInTheDocument();
  });
});
