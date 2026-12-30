<script lang="ts">
	import * as AlertDialog from "#lib/components/ui/alert-dialog/index.js";
	import { Button } from "#lib/components/ui/button/index.js";
	import TriangleAlertIcon from "@lucide/svelte/icons/triangle-alert";
	import DialogCallout from "./DialogCallout.svelte";

	let {
		title = "Stop upload?",
		confirmLabel = "Stop upload",
		onconfirm,
		oncancel,
	}: {
		title?: string;
		confirmLabel?: string;
		onconfirm: () => void;
		oncancel: () => void;
	} = $props();
</script>

<AlertDialog.Root open={true}>
	<AlertDialog.Content escapeKeydownBehavior="ignore" interactOutsideBehavior="ignore">
		<AlertDialog.Header>
			<AlertDialog.Title>{title}</AlertDialog.Title>
			<AlertDialog.Description>
				Files already uploaded are kept. The remaining files won't be uploaded.
			</AlertDialog.Description>
		</AlertDialog.Header>

		<DialogCallout icon={TriangleAlertIcon}>
			<div class="text-xs text-muted-foreground">
				To finish later, upload the same items again. Merge and Replace send every file again, including ones that already finished.
			</div>
		</DialogCallout>

		<AlertDialog.Footer>
			<Button variant="outline" size="sm" onclick={oncancel}>Keep going</Button>
			<Button variant="destructive" size="sm" onclick={onconfirm}>{confirmLabel}</Button>
		</AlertDialog.Footer>
	</AlertDialog.Content>
</AlertDialog.Root>
