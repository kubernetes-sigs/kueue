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
import TopologyDetail from "./TopologyDetail";
import { mockWebSocket, renderAtRoute } from "../testing/helpers";
import type { TopologyDetail as TopologyDetailData } from "../types";

vi.mock("../hooks/useWebSocket", () => ({ default: vi.fn() }));
vi.mock("../components/ViewYamlButton", () => ({
  default: ({ resourceType, resourceName }: { resourceType: string; resourceName: string }) => (
    <span>{`yaml:${resourceType}/${resourceName}`}</span>
  ),
}));

afterEach(cleanup);

type MockResponse = { data: TopologyDetailData | null; error: string | null };

const renderTopology = (response: MockResponse) => {
  mockWebSocket({ "/ws/topology/rack-topology": response });
  return renderAtRoute(<TopologyDetail />, "/topology/:topologyName", "/topology/rack-topology");
};

describe("TopologyDetail", () => {
  it("shows loading indicator while data is null", () => {
    renderTopology({ data: null, error: null });

    expect(screen.getByText("Loading...")).toBeInTheDocument();
    expect(screen.getByRole("progressbar")).toBeInTheDocument();
  });

  it("shows loading indicator while data belongs to another topology", () => {
    renderTopology({
      data: { name: "other-topology", spec: { levels: [] }, flavors: [], omittedPanels: [] },
      error: null,
    });

    expect(screen.getByText("Loading...")).toBeInTheDocument();
    expect(screen.getByRole("progressbar")).toBeInTheDocument();
  });

  it("shows error message when loading fails", () => {
    renderTopology({ data: null, error: "failed to load topology" });

    expect(screen.getByText("failed to load topology")).toBeInTheDocument();
  });

  it("renders levels and linked flavors", () => {
    renderTopology({
      data: {
        name: "rack-topology",
        spec: {
          levels: [{ nodeLabel: "cloud.com/block" }, { nodeLabel: "kubernetes.io/hostname" }],
        },
        flavors: [
          { name: "tas-b", nodeLabels: { pool: "b" } },
          { name: "tas-a", nodeLabels: { pool: "a" } },
        ],
        omittedPanels: [],
      },
      error: null,
    });

    expect(
      screen.getByRole("heading", { name: "Topology Detail: rack-topology" })
    ).toBeInTheDocument();
    expect(screen.getByText("cloud.com/block")).toBeInTheDocument();
    expect(screen.getByText("kubernetes.io/hostname")).toBeInTheDocument();
    const links = screen.getAllByRole("link");
    expect(links.map((l) => l.textContent)).toEqual(["tas-a", "tas-b"]);
    expect(links[0]).toHaveAttribute("href", "/resource-flavor/tas-a");
  });

  it("shows permission notice when flavors panel is omitted", () => {
    renderTopology({
      data: {
        name: "rack-topology",
        spec: { levels: [] },
        flavors: [],
        omittedPanels: ["flavors"],
      },
      error: null,
    });

    expect(
      screen.getByText("Resource flavors list unavailable due to permissions.")
    ).toBeInTheDocument();
  });
});
