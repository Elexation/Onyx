let selected = $state<Set<string>>(new Set());
let lastSelected = $state<string | null>(null);
let active = $state(false);
// What the last Shift+click added, so the next one can shrink it
let lastRange: string[] = [];

export const selection = {
	get items() { return selected; },
	get count() { return selected.size; },
	get isActive() { return active; },
	get lastSelected() { return lastSelected; },

	has(path: string): boolean {
		return selected.has(path);
	},

	select(path: string) {
		lastRange = [];
		if (selected.size === 1 && selected.has(path)) {
			selected = new Set();
			lastSelected = null;
			active = false;
		} else {
			selected = new Set([path]);
			lastSelected = path;
			active = true;
		}
	},

	toggle(path: string) {
		lastRange = [];
		const next = new Set(selected);
		if (next.has(path)) {
			next.delete(path);
		} else {
			next.add(path);
		}
		selected = next;
		lastSelected = path;
		active = next.size > 0;
	},

	selectRange(path: string, allPaths: string[]) {
		if (!lastSelected) {
			this.select(path);
			return;
		}
		const start = allPaths.indexOf(lastSelected);
		const end = allPaths.indexOf(path);
		if (start === -1 || end === -1) {
			this.select(path);
			return;
		}
		const lo = Math.min(start, end);
		const hi = Math.max(start, end);
		const next = new Set(selected);
		for (const p of lastRange) next.delete(p);
		lastRange = allPaths.slice(lo, hi + 1);
		for (const p of lastRange) next.add(p);
		// The anchor stays put, as in desktop file managers
		selected = next;
		active = true;
	},

	// Drops selected paths that are no longer listed
	retain(paths: Set<string>) {
		if ([...selected].every((p) => paths.has(p))) return;
		selected = new Set([...selected].filter((p) => paths.has(p)));
		if (lastSelected !== null && !paths.has(lastSelected)) lastSelected = null;
		lastRange = lastRange.filter((p) => paths.has(p));
		active = selected.size > 0;
	},

	selectAll(allPaths: string[]) {
		lastRange = [];
		selected = new Set(allPaths);
		active = allPaths.length > 0;
	},

	setExact(paths: Set<string>) {
		lastRange = [];
		selected = new Set(paths);
		lastSelected = null;
		active = paths.size > 0;
	},

	clear() {
		lastRange = [];
		selected = new Set();
		lastSelected = null;
		active = false;
	},
};
