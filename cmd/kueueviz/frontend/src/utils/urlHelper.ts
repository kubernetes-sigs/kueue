/*
Copyright 2025 The Kubernetes Authors.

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

import { env } from "../env";

/**
 * Gets the backend WebSocket URL from the environment variables. If neither
 * one is set, it falls back to the origin the page was served from.
 */
export const getBackendWebSocketUrl = (): string => {
  const backendUrl = env.REACT_APP_WEBSOCKET_URL || env.VITE_WEBSOCKET_URL;
  // The Helm chart builds "<scheme>://<host>", so an empty backend ingress
  // host leaves just "wss://". That string is not empty, but it has no host
  // to build on, so treat it as if nothing was set.
  if (backendUrl && !backendUrl.endsWith("://")) {
    return backendUrl.replace(/\/+$/, "");
  }
  // Nothing is set, so use the origin of the page itself. This is the
  // kueueViz.ingress.enabled layout: one ingress routes /ws, /api and /auth to
  // the backend and everything else to the frontend.
  const { protocol, host } = window.location;
  return `${protocol === "https:" ? "wss" : "ws"}://${host}`;
};

/** Converts a ws:// or wss:// URL to the matching http:// or https:// URL. */
export const convertWebSocketToHttp = (wsUrl: string): string => {
  return wsUrl.replace("ws://", "http://").replace("wss://", "https://");
};

/** Gets the backend HTTP URL for API calls. */
export const getBackendHttpUrl = (): string => {
  const wsUrl = getBackendWebSocketUrl();
  return convertWebSocketToHttp(wsUrl);
};

/**
 * Builds a complete WebSocket URL with the given path.
 * @param path - The WebSocket path, for example `/ws/workloads`.
 */
export const buildWebSocketUrl = (path: string): string => {
  const baseUrl = getBackendWebSocketUrl();
  return baseUrl.endsWith("/") && path.startsWith("/") ? baseUrl + path.slice(1) : baseUrl + path;
};

type QueryParameters = Record<string, string | null | undefined>;

/**
 * Builds a complete API URL with the given path and query parameters.
 * @param path - The API path, for example `/api/workload/my-workload`.
 * @param params - Query parameters; null and undefined values are omitted.
 */
export const buildApiUrl = (path: string, params: QueryParameters = {}): string => {
  const baseUrl = getBackendHttpUrl();
  const url = new URL(path, baseUrl);

  Object.entries(params).forEach(([key, value]) => {
    if (value !== null && value !== undefined) {
      url.searchParams.append(key, value);
    }
  });

  return url.toString();
};

export enum ResourceType {
  Workload = "workload",
  ClusterQueue = "clusterqueue",
  LocalQueue = "localqueue",
  Cohort = "cohort",
  ResourceFlavor = "resourceflavor",
}

type BuildResourceUrlOptions = {
  /** Namespace of the resource; omit for cluster-scoped resources. */
  namespace?: string;
  /** Output format of the response. */
  output?: "yaml";
};

/** Builds the backend API URL of a single resource. */
export const buildResourceUrl = (
  resourceType: ResourceType,
  resourceName: string,
  { namespace, output }: BuildResourceUrlOptions = {}
): string => {
  const path = `/api/${resourceType}/${resourceName}`;

  const params: QueryParameters = {};
  if (namespace) {
    params.namespace = namespace;
  }
  if (output) {
    params.output = output;
  }

  return buildApiUrl(path, params);
};
