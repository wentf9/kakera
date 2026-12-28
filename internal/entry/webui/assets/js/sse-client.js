(() => {
  "use strict";

  const STATES = Object.freeze({
    IDLE: "idle",
    CONNECTING: "connecting",
    CONNECTED: "connected",
    RECONNECTING: "reconnecting",
    UNAUTHORIZED: "unauthorized",
    UNAVAILABLE: "unavailable",
    DISCONNECTED: "disconnected",
  });

  function parseFrame(rawFrame) {
    if (!rawFrame) return null;
    const lines = String(rawFrame).split(/\r?\n/);
    let eventName = "";
    let id = "";
    let retry = null;
    const dataLines = [];

    for (let i = 0; i < lines.length; i++) {
      const line = lines[i];
      if (!line || line.startsWith(":")) {
        continue;
      }
      const colonIdx = line.indexOf(":");
      const field = colonIdx >= 0 ? line.slice(0, colonIdx) : line;
      let val = colonIdx >= 0 ? line.slice(colonIdx + 1) : "";
      if (val.startsWith(" ")) {
        val = val.slice(1);
      }
      if (field === "event") {
        eventName = val;
      } else if (field === "data") {
        dataLines.push(val);
      } else if (field === "id") {
        id = val;
      } else if (field === "retry") {
        const ms = Number.parseInt(val, 10);
        if (Number.isFinite(ms) && ms >= 0) {
          retry = ms;
        }
      }
    }

    if (dataLines.length === 0 && !eventName) {
      return null;
    }
    return {
      eventName: eventName || "message",
      dataRaw: dataLines.join("\n"),
      id,
      retry,
    };
  }

  function create(opts) {
    const cfg = opts || {};
    const url = cfg.url || "/kakera/api/v1/events";
    const getSecret = typeof cfg.getSecret === "function" ? cfg.getSecret : () => "";
    const onStateChange = typeof cfg.onStateChange === "function" ? cfg.onStateChange : null;
    const onEvent = typeof cfg.onEvent === "function" ? cfg.onEvent : null;
    const onDropped = typeof cfg.onDropped === "function" ? cfg.onDropped : null;
    const onUnauthorized = typeof cfg.onUnauthorized === "function" ? cfg.onUnauthorized : null;
    const onUnavailable = typeof cfg.onUnavailable === "function" ? cfg.onUnavailable : null;
    const minBackoffMs = Number(cfg.minBackoffMs) > 0 ? Number(cfg.minBackoffMs) : 1000;
    const maxBackoffMs = Number(cfg.maxBackoffMs) >= minBackoffMs ? Number(cfg.maxBackoffMs) : 30000;

    let state = STATES.IDLE;
    let enabled = false;
    let connSeq = 0;
    let abortController = null;
    let reconnectTimer = null;
    let backoffMs = minBackoffMs;
    const stats = {
      reconnects: 0,
      droppedTotal: 0,
      lastEventAt: null,
      lastEventType: "",
    };

    function setState(next) {
      if (state === next) return;
      state = next;
      if (onStateChange) {
        onStateChange(state, getStats());
      }
    }

    function clearReconnectTimer() {
      if (reconnectTimer !== null) {
        clearTimeout(reconnectTimer);
        reconnectTimer = null;
      }
    }

    function abortActive() {
      if (abortController) {
        try {
          abortController.abort();
        } catch (_) {
        }
        abortController = null;
      }
    }

    function scheduleReconnect(seq) {
      if (!enabled || seq !== connSeq) return;
      clearReconnectTimer();
      setState(STATES.RECONNECTING);
      const jitter = 0.8 + Math.random() * 0.4;
      const delay = Math.min(maxBackoffMs, Math.round(backoffMs * jitter));
      backoffMs = Math.min(maxBackoffMs, backoffMs * 2);
      reconnectTimer = setTimeout(() => {
        reconnectTimer = null;
        if (!enabled || seq !== connSeq) return;
        stats.reconnects += 1;
        openStream(seq);
      }, delay);
    }

    function dispatchFrame(frame) {
      if (!frame) return;
      if (frame.retry !== null) {
        backoffMs = Math.max(minBackoffMs, Math.min(maxBackoffMs, frame.retry));
      }
      if (!frame.dataRaw) return;

      let payload = null;
      try {
        payload = JSON.parse(frame.dataRaw);
      } catch (_) {
        return;
      }
      stats.lastEventAt = Date.now();
      const eventType = frame.eventName !== "message"
        ? frame.eventName
        : (payload && payload.type ? String(payload.type) : "message");
      stats.lastEventType = eventType;

      if (eventType === "dropped") {
        const count = payload && Number.isFinite(Number(payload.dropped)) ? Number(payload.dropped) : 1;
        stats.droppedTotal += Math.max(1, count);
        if (onDropped) {
          onDropped(payload || { dropped: count });
        }
        return;
      }

      if (onEvent) {
        onEvent(eventType, payload);
      }
    }

    async function openStream(seq) {
      if (!enabled || seq !== connSeq) return;
      abortActive();
      const ctrl = typeof AbortController !== "undefined" ? new AbortController() : null;
      abortController = ctrl;
      if (state !== STATES.RECONNECTING) {
        setState(STATES.CONNECTING);
      }

      const headers = { Accept: "text/event-stream" };
      const sec = String(getSecret() || "");
      if (sec) {
        headers.Authorization = "Bearer " + sec;
      }

      let resp;
      try {
        resp = await fetch(url, {
          method: "GET",
          headers,
          cache: "no-store",
          signal: ctrl ? ctrl.signal : undefined,
        });
      } catch (_) {
        if (!enabled || seq !== connSeq) return;
        scheduleReconnect(seq);
        return;
      }

      if (!enabled || seq !== connSeq) return;

      if (resp.status === 401) {
        setState(STATES.UNAUTHORIZED);
        if (onUnauthorized) {
          onUnauthorized();
        }
        return;
      }
      if (resp.status === 404 || resp.status === 501) {
        setState(STATES.UNAVAILABLE);
        if (onUnavailable) {
          onUnavailable(resp.status);
        }
        return;
      }
      if (!resp.ok || !resp.body || typeof resp.body.getReader !== "function") {
        scheduleReconnect(seq);
        return;
      }

      backoffMs = minBackoffMs;
      setState(STATES.CONNECTED);

      const reader = resp.body.getReader();
      const decoder = new TextDecoder("utf-8");
      let buffer = "";

      try {
        while (enabled && seq === connSeq) {
          const chunk = await reader.read();
          if (chunk.done) {
            break;
          }
          buffer += decoder.decode(chunk.value, { stream: true });
          const normalized = buffer.replace(/\r\n/g, "\n");
          const parts = normalized.split("\n\n");
          buffer = parts.pop() || "";
          for (let i = 0; i < parts.length; i++) {
            const frame = parseFrame(parts[i]);
            if (frame) {
              dispatchFrame(frame);
            }
          }
        }
        buffer += decoder.decode();
        if (buffer.trim()) {
          const tail = parseFrame(buffer.replace(/\r\n/g, "\n"));
          if (tail) {
            dispatchFrame(tail);
          }
        }
      } catch (_) {
        // Handled by reconnect check below
      } finally {
        try {
          reader.releaseLock();
        } catch (_) {
        }
      }

      if (enabled && seq === connSeq) {
        scheduleReconnect(seq);
      }
    }

    function connect() {
      enabled = true;
      connSeq += 1;
      clearReconnectTimer();
      backoffMs = minBackoffMs;
      openStream(connSeq);
    }

    function disconnect() {
      enabled = false;
      connSeq += 1;
      clearReconnectTimer();
      abortActive();
      setState(STATES.DISCONNECTED);
    }

    function reconnectNow() {
      if (!enabled) {
        connect();
        return;
      }
      connSeq += 1;
      clearReconnectTimer();
      abortActive();
      backoffMs = minBackoffMs;
      stats.reconnects += 1;
      openStream(connSeq);
    }

    function resetStats() {
      stats.reconnects = 0;
      stats.droppedTotal = 0;
      stats.lastEventAt = null;
      stats.lastEventType = "";
    }

    function getState() {
      return state;
    }

    function getStats() {
      return {
        state,
        reconnects: stats.reconnects,
        droppedTotal: stats.droppedTotal,
        lastEventAt: stats.lastEventAt,
        lastEventType: stats.lastEventType,
      };
    }

    return Object.freeze({
      STATES,
      connect,
      disconnect,
      reconnectNow,
      resetStats,
      getState,
      getStats,
    });
  }

  globalThis.kakeraSseClient = Object.freeze({
    STATES,
    parseFrame,
    create,
  });
})();
