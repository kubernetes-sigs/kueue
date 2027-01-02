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

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/bep/debounce"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"
	"kueueviz/middleware"
)

const (
	// writeDeadlineExtension defines the duration added to the current time to establish
	// an absolute write deadline on the underlying net.Conn before sending a WebSocket message.
	// This ensures that the server does not block indefinitely when attempting to write
	// to a slow or unresponsive client.
	writeDeadlineExtension = 5 * time.Second

	// debounceDelay is the duration to wait before triggering an update to the WebSocket client.
	// This prevents overwhelming the client and server during rapid informer events (e.g. pod churn).
	debounceDelay = 200 * time.Millisecond
)

// WebSocket upgrader
var upgrader = websocket.Upgrader{
	Subprotocols: []string{middleware.WebSocketBaseProtocol},
	CheckOrigin: func(r *http.Request) bool {
		return middleware.ValidateWebSocketOrigin(r.Header.Get("Origin"), r.Host)
	},
}

const (
	tokenValidationTimeout = 5 * time.Second
)

type secondaryWatch struct {
	gvk schema.GroupVersionKind
	gvr schema.GroupVersionResource
	// key limits the watch authorization to one object. Set it only when the
	// socket filter drops notifications for every other object.
	key cache.ObjectName
}

// gvksWithAuthorizedSecondaryWatches returns primary plus each secondary GVK the
// caller may watch. primary is included as-is because route middleware already
// authorized it; pass nil when every informer is optional, as with /ws/namespaces.
// A nil authorizer keeps every secondary informer. An authorization error fails
// the socket closed and returns no GVKs; callers still pass that result to
// GenericWebSocketHandler so it can write the close frame.
// A request that the middleware already rejected also returns no GVKs, and it
// makes no authorization check.
func (h *Handlers) gvksWithAuthorizedSecondaryWatches(c *gin.Context, identity middleware.Identity, primary []schema.GroupVersionKind, secondary ...secondaryWatch) []schema.GroupVersionKind {
	// The request gets only the close frame of that rejection. A check here can
	// fail and replace its close code.
	if _, rejected := c.Get(middleware.ContextKeyWSError); rejected {
		return nil
	}
	gvks := make([]schema.GroupVersionKind, 0, len(primary)+len(secondary))
	gvks = append(gvks, primary...)
	if h.authorizer == nil {
		for _, watch := range secondary {
			gvks = append(gvks, watch.gvk)
		}
		return gvks
	}

	for _, watch := range secondary {
		allowed, err := h.authorizer.Authorize(c.Request.Context(), identity, middleware.ResourceAccess("watch", watch.gvr, watch.key.Namespace, watch.key.Name))
		if err != nil {
			middleware.AbortWithWebSocketAwareStatus(c, http.StatusServiceUnavailable, "authorization service unavailable", middleware.WSCloseServiceUnavailable)
			return nil
		}
		if allowed {
			gvks = append(gvks, watch.gvk)
		}
	}
	return gvks
}

// GenericWebSocketHandler creates a WebSocket endpoint with informer-based real-time updates
// Accepts one or more GroupVersionKinds to watch for changes
func (h *Handlers) GenericWebSocketHandler(dataFetcher func(ctx context.Context) (any, error), gvks ...schema.GroupVersionKind) gin.HandlerFunc {
	return h.webSocketHandler(dataFetcher, gvks, nil)
}

// informerFilter runs before debouncing. oldObj is set only for updates.
type informerFilter func(gvk schema.GroupVersionKind, oldObj, obj any) bool

func (h *Handlers) webSocketHandler(dataFetcher func(ctx context.Context) (any, error), gvks []schema.GroupVersionKind, filter informerFilter) gin.HandlerFunc {
	return func(c *gin.Context) {
		startTime := time.Now()
		slog.Debug("WebSocket handler started")

		// Extract the bearer token stored by auth.Middleware (empty when auth is disabled).
		token, _ := c.Get(middleware.ContextKeyToken)
		tokenStr, _ := token.(string)

		// Upgrade the HTTP connection to a WebSocket connection
		connStart := time.Now()
		conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			slog.Debug("Failed to upgrade to WebSocket", "error", err)
			return
		}
		defer conn.Close()
		conn.SetReadLimit(8192)
		slog.Debug("WebSocket connection established", "duration", time.Since(connStart))

		if wsErr, exists := c.Get(middleware.ContextKeyWSError); exists {
			wsStatus, _ := c.Get(middleware.ContextKeyWSStatus)
			code := websocket.ClosePolicyViolation
			if status, ok := wsStatus.(int); ok {
				code = status
			}
			_ = conn.SetWriteDeadline(time.Now().Add(writeDeadlineExtension))
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(code, wsErr.(string)))
			return
		}

		ctx, cancel := context.WithCancel(c.Request.Context())
		defer cancel()

		// Read pump: gorilla/websocket requires an active reader to process control
		// frames and detect client disconnects. On any read error, cancel the context
		// to unblock handleInformerUpdates and trigger informer cleanup.
		go func() {
			defer cancel()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()

		// Send initial data
		if err := h.sendData(ctx, conn, dataFetcher); err != nil {
			slog.Error("Error sending initial data", "error", err)
			closeWebSocketIfServiceUnavailable(conn, err)
			return
		}

		// Use informer-based updates for real-time streaming
		h.handleInformerUpdates(ctx, conn, tokenStr, dataFetcher, gvks, filter)

		slog.Debug("WebSocket handler completed", "duration", time.Since(startTime))
	}
}

// sendData fetches and sends data through the WebSocket connection
func (h *Handlers) sendData(ctx context.Context, conn *websocket.Conn, dataFetcher func(ctx context.Context) (any, error)) error {
	fetchStart := time.Now()
	data, err := dataFetcher(ctx)
	if err != nil {
		return err
	}
	slog.Debug("Data fetched", "duration", time.Since(fetchStart))

	marshalStart := time.Now()
	jsonData, err := json.Marshal(data)
	if err != nil {
		return err
	}
	slog.Debug("Data marshaled into JSON", "duration", time.Since(marshalStart))

	if err := conn.SetWriteDeadline(time.Now().Add(writeDeadlineExtension)); err != nil {
		return err
	}

	writeStart := time.Now()
	err = conn.WriteMessage(websocket.TextMessage, jsonData)
	if err != nil {
		return err
	}
	slog.Debug("Message sent to client", "duration", time.Since(writeStart))

	return nil
}

func closeWebSocketIfServiceUnavailable(conn *websocket.Conn, err error) {
	if errors.Is(err, errAuthorizationServiceUnavailable) {
		_ = conn.SetWriteDeadline(time.Now().Add(writeDeadlineExtension))
		_ = conn.WriteMessage(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(middleware.WSCloseServiceUnavailable, errAuthorizationServiceUnavailable.Error()),
		)
	}
}

// handleInformerUpdates uses Kubernetes informers to stream real-time changes
// Supports watching multiple resource types by registering handlers for all provided GVKs
func (h *Handlers) handleInformerUpdates(
	ctx context.Context,
	conn *websocket.Conn,
	token string,
	dataFetcher func(ctx context.Context) (any, error),
	gvks []schema.GroupVersionKind,
	filter informerFilter,
) {
	// Channel to signal when debounced update should be sent
	updateChan := make(chan struct{}, 1)

	// Debounce rapid informer events (e.g. pod churn) into a single update
	debounced := debounce.New(debounceDelay)
	triggerUpdate := func(gvk schema.GroupVersionKind, oldObj, obj any) {
		if filter != nil && !filter(gvk, oldObj, obj) {
			return
		}
		debounced(func() {
			select {
			case updateChan <- struct{}{}:
			default:
				// Channel already has a pending update
			}
		})
	}

	type registrationInfo struct {
		gvk schema.GroupVersionKind
		reg cache.ResourceEventHandlerRegistration
	}

	// Track all registrations for cleanup
	var registrations []registrationInfo
	defer func() {
		for _, r := range registrations {
			// Cleanup must remove handlers even after the stream is cancelled.
			informer, err := h.client.GetInformerForKind(context.WithoutCancel(ctx), r.gvk)
			if err == nil {
				if err := informer.RemoveEventHandler(r.reg); err != nil {
					slog.Error("Error removing event handler", "gvk", r.gvk, "error", err)
				}
			}
		}
	}()

	// Register event handlers for all provided GVKs
	for _, gvk := range gvks {
		informer, err := h.client.GetInformerForKind(ctx, gvk)
		if err != nil {
			slog.Error("Error getting informer", "gvk", gvk, "error", err)
			continue
		}

		registration, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj any) {
				slog.Debug("Informer: object added", "gvk", gvk)
				triggerUpdate(gvk, nil, obj)
			},
			UpdateFunc: func(oldObj, newObj any) {
				slog.Debug("Informer: object updated", "gvk", gvk)
				triggerUpdate(gvk, oldObj, newObj)
			},
			DeleteFunc: func(obj any) {
				slog.Debug("Informer: object deleted", "gvk", gvk)
				triggerUpdate(gvk, nil, obj)
			},
		})
		if err != nil {
			slog.Error("Error adding event handler", "gvk", gvk, "error", err)
			continue
		}
		registrations = append(registrations, registrationInfo{gvk: gvk, reg: registration})
	}

	// Periodic token re-validation: close the connection if the bearer token
	// is revoked or has expired. Only active when a TokenValidator is wired in.
	var authTicker *time.Ticker
	var authTickerC <-chan time.Time
	if h.validator != nil && token != "" {
		authTicker = time.NewTicker(h.tokenRevalidationInterval)
		defer authTicker.Stop()
		authTickerC = authTicker.C
	}

	var heartbeatTicker *time.Ticker
	var heartbeatTickerC <-chan time.Time

	if h.heartbeatInterval > 0 {
		heartbeatTicker = time.NewTicker(h.heartbeatInterval)
		defer heartbeatTicker.Stop()
		heartbeatTickerC = heartbeatTicker.C
	}

	// Handle updates from the informers
	for {
		select {
		case <-ctx.Done():
			return
		case <-authTickerC:
			// Use a short timeout so a slow or unavailable API server cannot
			// block this goroutine indefinitely.
			validateCtx, validateCancel := context.WithTimeout(ctx, tokenValidationTimeout)
			ok, err := h.validator.ValidateToken(validateCtx, token)
			validateCancel()
			if err != nil {
				slog.Warn("Token re-validation failed; closing WebSocket", "error", err)
			} else if !ok {
				slog.Info("Bearer token is no longer valid; closing WebSocket")
			}
			if err != nil || !ok {
				// Set a write deadline so the close-frame write cannot block indefinitely.
				_ = conn.SetWriteDeadline(time.Now().Add(writeDeadlineExtension))
				_ = conn.WriteMessage(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "token expired or revoked"),
				)
				return
			}
		case <-updateChan:
			if err := h.sendData(ctx, conn, dataFetcher); err != nil {
				slog.Error("Error sending update", "error", err)
				closeWebSocketIfServiceUnavailable(conn, err)
				return
			}

		case <-heartbeatTickerC:
			if err := conn.WriteControl(
				websocket.PingMessage,
				nil,
				time.Now().Add(writeDeadlineExtension),
			); err != nil {
				slog.Warn("Failed to send WebSocket heartbeat", "error", err)
				return
			}
		}
	}
}
