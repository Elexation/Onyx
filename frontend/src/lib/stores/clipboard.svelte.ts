import { move, copy } from "#lib/api/files.js";
import type { BatchResult } from "#lib/api/files.js";

export type ClipboardMode = "copy" | "cut";

// Raw: only ever reassigned, and every visible row looks itself up in it
let paths = $state.raw<string[]>([]);
let mode = $state<ClipboardMode>("copy");
let pasting = $state(false);
const cutPaths = $derived(new Set(mode === "cut" ? paths : []));

export const clipboard = {
	get paths() { return paths; },
	get mode() { return mode; },
	get pasting() { return pasting; },
	get hasItems() { return paths.length > 0; },

	isCut(path: string): boolean {
		return cutPaths.has(path);
	},

	copy(items: string[]) {
		paths = [...items];
		mode = "copy";
	},

	cut(items: string[]) {
		paths = [...items];
		mode = "cut";
	},

	async paste(destination: string): Promise<BatchResult[]> {
		if (paths.length === 0 || pasting) return [];
		const fn = mode === "cut" ? move : copy;
		const sent = paths;
		pasting = true;
		try {
			const res = await fn(sent, destination);
			// Keep failed items to paste again, unless something else was copied or cut meanwhile.
			// Results come back in request order.
			if (paths === sent) paths = sent.filter((_, i) => res.results[i] && !res.results[i].success);
			return res.results;
		} finally {
			pasting = false;
		}
	},

	clear() {
		paths = [];
	},
};
