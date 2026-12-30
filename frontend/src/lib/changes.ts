import { endSession } from "#lib/api.ts";

type Listener = (payload: any) => void;
type BehindListener = () => void;

let es: EventSource | null = null;
let active = false;
let reconnectTimer: ReturnType<typeof setTimeout> | null = null;

const listeners = new Map<string, Set<Listener>>();
const behindListeners = new Set<BehindListener>();

// Refetch everything: changes may have been missed
function notifyBehind() {
	for (const fn of behindListeners) {
		try {
			fn();
		} catch (err) {
			console.error("changes onBehind listener error", err);
		}
	}
}

// The browser gives up on any non-200 reply, so retry here, unless the session is what ended
async function reconnect() {
	reconnectTimer = null;
	const signedOut = await fetch("/api/auth/status", { credentials: "include" })
		.then(async (res) => res.ok && !(await res.json()).authenticated)
		.catch(() => false);
	if (!active) return;
	if (signedOut) {
		changes.stop();
		await endSession();
		return;
	}
	connect(true);
}

function connect(resumed = false) {
	// A reconnect scheduled before stop() must not reopen the stream
	if (es || !active) return;
	es = new EventSource("/api/changes");
	// A new stream starts at the latest event, so whatever happened while it was down is lost
	if (resumed) es.addEventListener("open", notifyBehind, { once: true });
	es.onerror = () => {
		if (es?.readyState === EventSource.CLOSED) {
			disconnect();
			if (active) reconnectTimer = setTimeout(reconnect, 5000);
		}
	};
	es.onmessage = (e) => {
		let msg: { type: string; payload?: any };
		try {
			msg = JSON.parse(e.data);
		} catch {
			return;
		}
		if (msg.type === "behind") {
			notifyBehind();
			return;
		}
		const subs = listeners.get(msg.type);
		if (!subs) return;
		for (const fn of subs) {
			try {
				fn(msg.payload);
			} catch (err) {
				console.error("changes listener error", err);
			}
		}
	};
}

function disconnect() {
	if (!es) return;
	es.close();
	es = null;
}

export const changes = {
	start(): void {
		if (active) return;
		active = true;
		connect();
	},

	stop(): void {
		if (!active) return;
		active = false;
		if (reconnectTimer) clearTimeout(reconnectTimer);
		reconnectTimer = null;
		disconnect();
	},

	on(type: string, fn: Listener): () => void {
		let set = listeners.get(type);
		if (!set) {
			set = new Set();
			listeners.set(type, set);
		}
		set.add(fn);
		return () => {
			const s = listeners.get(type);
			if (!s) return;
			s.delete(fn);
			if (s.size === 0) listeners.delete(type);
		};
	},

	onBehind(fn: BehindListener): () => void {
		behindListeners.add(fn);
		return () => {
			behindListeners.delete(fn);
		};
	},
};
