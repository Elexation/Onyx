import { getSettings } from "#lib/api/settings.js";
import { changes } from "#lib/changes.ts";

let enabled = $state(true);

export const sharesEnabled = {
	get enabled() { return enabled; },

	set(value: boolean) {
		enabled = value;
	},

	async refresh() {
		try {
			const s = await getSettings();
			enabled = s.values["shares.enabled"] !== "false";
		} catch {
			// ignore
		}
	},
};

// Dialogs make promises from this, so a change on another tab or device must reach it
changes.on("settings.changed", () => {
	sharesEnabled.refresh();
});
changes.onBehind(() => {
	sharesEnabled.refresh();
});
