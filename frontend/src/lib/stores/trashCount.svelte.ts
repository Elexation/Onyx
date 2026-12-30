import { trashCount as fetchTrashCount } from "#lib/api/trash.js";
import { changes } from "#lib/changes.ts";

let count = $state(0);
let unsub: (() => void) | null = null;
let seq = 0;
let debounceTimer: ReturnType<typeof setTimeout> | undefined;

export const trashCount = {
	get count() { return count; },

	set(value: number) {
		seq++;
		count = value;
	},

	async refresh() {
		const mine = ++seq;
		try {
			const res = await fetchTrashCount();
			if (mine === seq) count = res.count;
		} catch {
			// ignore
		}
	},

	startPolling() {
		if (unsub) return;
		this.refresh();
		const offTrash = changes.on("trash.changed", () => {
			// Deleting many files sends one event each
			clearTimeout(debounceTimer);
			debounceTimer = setTimeout(() => this.refresh(), 250);
		});
		const offBehind = changes.onBehind(() => this.refresh());
		unsub = () => {
			clearTimeout(debounceTimer);
			offTrash();
			offBehind();
		};
	},

	stopPolling() {
		if (unsub) {
			unsub();
			unsub = null;
		}
	},
};
