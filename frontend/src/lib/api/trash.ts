import { paced, request } from "#lib/api.ts";
import { inBatches } from "#lib/api/files.ts";
import type { TrashItem } from "#lib/types.ts";

export type RestoreStrategy = "replace" | "keepBoth" | "skip";

export type RestoreConflictMeta = { size: number; modTime: number };

export type RestoreConflictItem = {
	id: string;
	path: string;
	isDir: boolean;
	existingIsDir: boolean;
	existing: RestoreConflictMeta;
	restoring: RestoreConflictMeta;
};

export async function listTrash(): Promise<{ items: TrashItem[]; count: number }> {
	return request<{ items: TrashItem[]; count: number }>("GET", "/api/trash");
}

export async function trashCount(): Promise<{ count: number }> {
	return request<{ count: number }>("GET", "/api/trash/count");
}

export async function checkRestoreConflicts(
	ids: string[],
): Promise<{ conflicts: RestoreConflictItem[] }> {
	return request<{ conflicts: RestoreConflictItem[] }>(
		"POST",
		"/api/trash/check-restore-conflicts",
		{ ids },
	);
}

export type RestoreResult = { id: string; status: "restored" | "skipped" | "conflict" | "failed" };

// Restore items in server-sized chunks. A chunk whose request fails counts as failed.
export async function restoreTrashItems(
	ids: string[],
	strategies: Record<string, RestoreStrategy> = {},
): Promise<RestoreResult[]> {
	return inBatches(ids, async (chunk) => {
		const items = chunk.map((id) => ({ id, strategy: strategies[id] }));
		try {
			return (await paced(() => request<{ results: RestoreResult[] }>("POST", "/api/trash/restore", { items }))).results;
		} catch {
			return chunk.map((id) => ({ id, status: "failed" as const }));
		}
	});
}

// Delete items for good. Returns the ids that may still be in trash.
export async function permanentDeleteTrashItems(ids: string[]): Promise<string[]> {
	return inBatches(ids, async (chunk) => {
		try {
			return (await paced(() => request<{ failed: string[] }>("DELETE", "/api/trash/items", { ids: chunk }))).failed;
		} catch {
			return chunk;
		}
	});
}

export async function permanentDeleteTrashItem(id: string): Promise<{ status: string }> {
	return request<{ status: string }>("DELETE", `/api/trash/${id}`);
}

export async function emptyTrash(): Promise<{ status: string; failed: number }> {
	return request<{ status: string; failed: number }>("DELETE", "/api/trash");
}
