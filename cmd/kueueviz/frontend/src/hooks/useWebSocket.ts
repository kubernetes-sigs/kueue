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

import { useEffect, useState } from "react";
import { buildWebSocketUrl } from "../utils/urlHelper";
import { useAuth } from "../context/AuthContext";

const WS_CLOSE_NORMAL = 1000;
const WS_CLOSE_GOING_AWAY = 1001;
const WS_CLOSE_POLICY_VIOLATION = 1008;

// Custom WebSocket close codes for granular error reporting
const WS_CLOSE_BAD_REQUEST = 4000;
const WS_CLOSE_UNAUTHORIZED = 4001;
const WS_CLOSE_SERVICE_UNAVAILABLE = 4002;
const WS_CLOSE_FORBIDDEN = 4003;

const WS_BASE_PROTOCOL = "kueueviz.v1";
const WS_TOKEN_PROTOCOL_PREFIX = "kueueviz.auth.";

export const MALFORMED_MESSAGE_ERROR = "Received malformed data from the server.";

// WebSocket subprotocol values must be valid RFC 6455 tokens.
const encodeTokenForProtocol = (token: string): string =>
  btoa(token).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/g, "");

type ParseResult<T> =
  | {
      data: T;
      error: null;
    }
  | {
      data: null;
      error: string;
    };

/**
 * Parses a raw WebSocket message as JSON.
 * The result is cast to T without runtime validation; T only types the
 * caller's field access.
 * Returns { data, error } so callers can handle failures gracefully.
 */
export const parseWebSocketMessage = <T = unknown>(raw: unknown): ParseResult<T> => {
  if (typeof raw !== "string") {
    return { data: null, error: MALFORMED_MESSAGE_ERROR };
  }
  try {
    return { data: JSON.parse(raw) as T, error: null };
  } catch {
    return { data: null, error: MALFORMED_MESSAGE_ERROR };
  }
};

type WebSocketResult<T> = {
  data: T | null;
  error: string | null;
};

const useWebSocket = <T = unknown>(url: string): WebSocketResult<T> => {
  const [data, setData] = useState<T | null>(null);
  const [error, setError] = useState<string | null>(null);
  const { token } = useAuth();
  const fullUrl = buildWebSocketUrl(url);

  useEffect(() => {
    const protocols = [WS_BASE_PROTOCOL];
    if (token) {
      protocols.push(`${WS_TOKEN_PROTOCOL_PREFIX}${encodeTokenForProtocol(token)}`);
    }
    const ws = new WebSocket(fullUrl, protocols);
    let handledErrorEvent = false;

    ws.onopen = () => {
      handledErrorEvent = false;
      setError(null);
    };

    ws.onmessage = (event) => {
      const result = parseWebSocketMessage<T>(event.data);
      if (result.error !== null) {
        setError(result.error);
      } else {
        setData(result.data);
      }
    };

    ws.onerror = () => {
      handledErrorEvent = true;
      if (ws.readyState === WebSocket.CONNECTING) {
        setError("Failed to connect to WebSocket.");
      } else {
        setError("WebSocket connection failed.");
      }
      ws.close(WS_CLOSE_NORMAL);
    };

    ws.onclose = (event) => {
      if (handledErrorEvent) {
        return;
      }
      switch (event.code) {
        case WS_CLOSE_NORMAL:
        case WS_CLOSE_GOING_AWAY:
          // Normal closures, no error needed.
          break;
        case WS_CLOSE_POLICY_VIOLATION:
          setError("WebSocket connection closed: Token expired or revoked. Please log in again.");
          break;
        case WS_CLOSE_BAD_REQUEST:
          setError(event.reason || "WebSocket connection closed: Bad Request.");
          break;
        case WS_CLOSE_UNAUTHORIZED:
          setError(event.reason || "WebSocket connection closed: Unauthorized.");
          break;
        case WS_CLOSE_SERVICE_UNAVAILABLE:
          setError(event.reason || "WebSocket connection closed: Service Unavailable.");
          break;
        case WS_CLOSE_FORBIDDEN:
          setError(event.reason || "WebSocket connection closed: Forbidden.");
          break;
        default:
          setError(
            `WebSocket connection closed unexpectedly (code: ${event.code}). Please refresh the page.`
          );
          break;
      }
    };

    return () => {
      ws.close(WS_CLOSE_NORMAL);
    };
  }, [fullUrl, token]);

  return { data, error };
};

export default useWebSocket;
