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
import Topologies from "./Topologies";
import { mockWebSocket, renderWithRouter } from "../testing/helpers";

vi.mock("../hooks/useWebSocket", () => ({ default: vi.fn() }));
vi.mock("../components/ViewYamlButton", () => ({
  default: ({ resourceType, resourceName }) => (
    <span>{`yaml:${resourceType}/${resourceName}`}</span>
  ),
}));

afterEach(cleanup);

const render = (response) => {
  mockWebSocket({ "/ws/topologies": response });
  return renderWithRouter(<Topologies />);
};

describe("Topologies", () => {
  it("shows a spinner while loading and handles errors", () => {
    render({ data: null, error: null });
    expect(screen.getByRole("progressbar")).toBeInTheDocument();

    cleanup();
    render({ data: null, error: "boom" });
    expect(screen.getByText("boom")).toBeInTheDocument();
  });

  it("shows empty message when no topologies exist", () => {
    render({ data: [], error: null });
    expect(screen.getByText("No Topologies found.")).toBeInTheDocument();
  });

  it("lists topologies sorted by name with levels and YAML buttons", () => {
    render({
      data: [
        { name: "rack-b", spec: { levels: [{ nodeLabel: "kubernetes.io/hostname" }] } },
        {
          name: "block-a",
          spec: {
            levels: [{ nodeLabel: "cloud.com/block" }, { nodeLabel: "kubernetes.io/hostname" }],
          },
        },
      ],
      error: null,
    });

    const links = screen.getAllByRole("link");
    expect(links.map((link) => link.textContent)).toEqual(["block-a", "rack-b"]);
    expect(links[0]).toHaveAttribute("href", "/topology/block-a");

    const row = links[0].closest("tr");
    expect(within(row).getByText("cloud.com/block → kubernetes.io/hostname")).toBeInTheDocument();
    expect(within(row).getByText("yaml:topology/block-a")).toBeInTheDocument();
  });
});
