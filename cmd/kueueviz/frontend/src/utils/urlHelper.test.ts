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

import { beforeEach, describe, expect, it, vi } from "vitest";
import { env } from "../env";
import {
  buildApiUrl,
  buildResourceUrl,
  buildWebSocketUrl,
  convertWebSocketToHttp,
  getBackendHttpUrl,
  getBackendWebSocketUrl,
  ResourceType,
} from "./urlHelper";

// env.js reads `window['env']` at module load time, which doesn't exist in
// the "node" vitest environment this project uses. Mock the module with a
// plain, mutable object instead of importing the real one.
vi.mock("../env", () => ({ env: {} }));

// Reset the mocked env object before every test so each test starts from a
// clean slate regardless of what a previous test set.
const ENV_KEYS = ["REACT_APP_WEBSOCKET_URL", "VITE_WEBSOCKET_URL"];

// urlHelper uses the origin of the page when no backend URL is set. The
// "node" test environment has no window, so build a fake one with only the
// fields urlHelper reads. Keep this file on "node": under jsdom this would
// replace the real window.
const stubLocation = (protocol: string, host: string) =>
  vi.stubGlobal("window", { location: { protocol, host } });

beforeEach(() => {
  ENV_KEYS.forEach((key) => delete env[key]);
  stubLocation("http:", "dashboard.example");
});

// ---------------------------------------------------------------------------
// getBackendWebSocketUrl
// ---------------------------------------------------------------------------
describe("getBackendWebSocketUrl", () => {
  it("returns REACT_APP_WEBSOCKET_URL when set", () => {
    env.REACT_APP_WEBSOCKET_URL = "ws://backend:8080";
    expect(getBackendWebSocketUrl()).toBe("ws://backend:8080");
  });

  it("falls back to VITE_WEBSOCKET_URL when REACT_APP_WEBSOCKET_URL is unset", () => {
    env.VITE_WEBSOCKET_URL = "ws://vite-backend:8080";
    expect(getBackendWebSocketUrl()).toBe("ws://vite-backend:8080");
  });

  it("prefers REACT_APP_WEBSOCKET_URL when both are set", () => {
    env.REACT_APP_WEBSOCKET_URL = "ws://react-backend:8080";
    env.VITE_WEBSOCKET_URL = "ws://vite-backend:8080";
    expect(getBackendWebSocketUrl()).toBe("ws://react-backend:8080");
  });

  it("falls back to the page origin when neither variable is configured", () => {
    expect(getBackendWebSocketUrl()).toBe("ws://dashboard.example");
  });

  it("falls back to the page origin when the configured value is an empty string", () => {
    env.REACT_APP_WEBSOCKET_URL = "";
    expect(getBackendWebSocketUrl()).toBe("ws://dashboard.example");
  });

  it("falls back to the page origin when the configured value is a bare scheme", () => {
    // charts/kueue/templates/kueueviz/frontend-configmap.yaml builds
    // "<scheme>://<host>" with no default for the host, so an empty backend
    // ingress host leaves just "wss://": not empty, but not usable either.
    env.REACT_APP_WEBSOCKET_URL = "wss://";
    expect(getBackendWebSocketUrl()).toBe("ws://dashboard.example");
  });

  it("uses wss when the page is served over https", () => {
    stubLocation("https:", "dashboard.example");
    expect(getBackendWebSocketUrl()).toBe("wss://dashboard.example");
  });
});

// ---------------------------------------------------------------------------
// convertWebSocketToHttp
// ---------------------------------------------------------------------------
describe("convertWebSocketToHttp", () => {
  it("converts ws:// to http://", () => {
    expect(convertWebSocketToHttp("ws://localhost:8080")).toBe("http://localhost:8080");
  });

  it("converts wss:// to https://", () => {
    expect(convertWebSocketToHttp("wss://localhost:8080")).toBe("https://localhost:8080");
  });

  it("leaves already-http URLs unchanged", () => {
    expect(convertWebSocketToHttp("http://localhost:8080")).toBe("http://localhost:8080");
  });

  it("only replaces the first occurrence of the scheme", () => {
    // Guards against accidentally converting a ws:// substring that appears
    // later in the URL (e.g. inside a path or query parameter).
    expect(convertWebSocketToHttp("ws://localhost:8080/path?next=ws://other")).toBe(
      "http://localhost:8080/path?next=ws://other"
    );
  });
});

// ---------------------------------------------------------------------------
// getBackendHttpUrl
// ---------------------------------------------------------------------------
describe("getBackendHttpUrl", () => {
  it("removes trailing slashes before an auth path is appended", () => {
    env.REACT_APP_WEBSOCKET_URL = "wss://backend.example///";
    expect(getBackendHttpUrl() + "/auth/status").toBe("https://backend.example/auth/status");
  });

  it("derives an http URL from the configured ws backend URL", () => {
    env.REACT_APP_WEBSOCKET_URL = "ws://backend:8080";
    expect(getBackendHttpUrl()).toBe("http://backend:8080");
  });

  it("derives an https URL from the configured wss backend URL", () => {
    env.REACT_APP_WEBSOCKET_URL = "wss://backend:8080";
    expect(getBackendHttpUrl()).toBe("https://backend:8080");
  });

  it("derives an http URL from the page origin when no backend URL is set", () => {
    expect(getBackendHttpUrl()).toBe("http://dashboard.example");
  });
});

// ---------------------------------------------------------------------------
// buildWebSocketUrl
// ---------------------------------------------------------------------------
describe("buildWebSocketUrl", () => {
  it("appends the given path to the backend websocket URL", () => {
    env.REACT_APP_WEBSOCKET_URL = "ws://backend:8080";
    expect(buildWebSocketUrl("/ws/workloads")).toBe("ws://backend:8080/ws/workloads");
  });

  it.each(["ws://backend:8080", "wss://dashboard.example/kueue"])(
    "joins a backend ending in a slash to the workload endpoint: %s",
    (base) => {
      env.REACT_APP_WEBSOCKET_URL = base + "/";
      expect(buildWebSocketUrl("/ws/workloads")).toBe(base + "/ws/workloads");
    }
  );

  it("does not insert a separator if the path lacks a leading slash", () => {
    env.REACT_APP_WEBSOCKET_URL = "ws://backend:8080";
    expect(buildWebSocketUrl("ws/workloads")).toBe("ws://backend:8080ws/workloads");
  });

  it("appends the path to the page origin when no backend URL is configured", () => {
    expect(buildWebSocketUrl("/ws/workloads")).toBe("ws://dashboard.example/ws/workloads");
  });
});

// ---------------------------------------------------------------------------
// buildApiUrl
// ---------------------------------------------------------------------------
describe("buildApiUrl", () => {
  beforeEach(() => {
    env.REACT_APP_WEBSOCKET_URL = "ws://backend:8080";
  });

  it("builds a URL with no query parameters", () => {
    expect(buildApiUrl("/api/workloads")).toBe("http://backend:8080/api/workloads");
  });

  it("appends provided query parameters", () => {
    expect(buildApiUrl("/api/workloads", { namespace: "team-a" })).toBe(
      "http://backend:8080/api/workloads?namespace=team-a"
    );
  });

  it("appends multiple query parameters", () => {
    const url = buildApiUrl("/api/workloads", { namespace: "team-a", output: "yaml" });
    expect(url).toBe("http://backend:8080/api/workloads?namespace=team-a&output=yaml");
  });

  it("omits parameters whose value is null", () => {
    expect(buildApiUrl("/api/workloads", { namespace: null })).toBe(
      "http://backend:8080/api/workloads"
    );
  });

  it("omits parameters whose value is undefined", () => {
    expect(buildApiUrl("/api/workloads", { namespace: undefined })).toBe(
      "http://backend:8080/api/workloads"
    );
  });

  it("keeps parameters whose value is an empty string", () => {
    expect(buildApiUrl("/api/workloads", { namespace: "" })).toBe(
      "http://backend:8080/api/workloads?namespace="
    );
  });

  it("URL-encodes parameter values containing special characters", () => {
    expect(buildApiUrl("/api/workloads", { name: "my job/1" })).toBe(
      "http://backend:8080/api/workloads?name=my+job%2F1"
    );
  });
});

// ---------------------------------------------------------------------------
// buildResourceUrl
// ---------------------------------------------------------------------------
describe("buildResourceUrl", () => {
  beforeEach(() => {
    env.REACT_APP_WEBSOCKET_URL = "ws://backend:8080";
  });

  it("builds a URL with just resource type and name", () => {
    expect(buildResourceUrl(ResourceType.Workload, "my-workload")).toBe(
      "http://backend:8080/api/workload/my-workload"
    );
  });

  it("includes namespace when provided", () => {
    expect(buildResourceUrl(ResourceType.Workload, "my-workload", { namespace: "team-a" })).toBe(
      "http://backend:8080/api/workload/my-workload?namespace=team-a"
    );
  });

  it("includes output format when provided", () => {
    expect(buildResourceUrl(ResourceType.ClusterQueue, "my-cq", { output: "yaml" })).toBe(
      "http://backend:8080/api/clusterqueue/my-cq?output=yaml"
    );
  });

  it("includes both namespace and output when both are provided", () => {
    const url = buildResourceUrl(ResourceType.Workload, "my-workload", {
      namespace: "team-a",
      output: "yaml",
    });
    expect(url).toBe("http://backend:8080/api/workload/my-workload?namespace=team-a&output=yaml");
  });

  it("omits namespace for cluster-scoped resources when not provided", () => {
    expect(buildResourceUrl(ResourceType.ClusterQueue, "my-cq")).toBe(
      "http://backend:8080/api/clusterqueue/my-cq"
    );
  });
});
