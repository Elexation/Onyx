export type Section = { id: string; label: string; keywords?: string };
export type ScopeGroup = { label: string; scope: "read" | "upload" | "full"; sections: Section[] };

export const overview: Section[] = [
	{ id: "authentication", label: "Authentication", keywords: "auth bearer token header" },
	{ id: "scopes", label: "Scopes", keywords: "read upload full permissions" },
	{ id: "errors", label: "Errors & Conventions", keywords: "error timestamp unix path" },
];

export const groups: ScopeGroup[] = [
	{
		label: "Read",
		scope: "read",
		sections: [
			{ id: "files", label: "Files", keywords: "GET list directory file info metadata /api/files" },
			{ id: "download", label: "Download", keywords: "GET zip archive attachment /api/download" },
			{ id: "preview", label: "Preview", keywords: "GET inline serve /api/preview" },
			{ id: "search", label: "Search", keywords: "GET query fulltext filename /api/search" },
			{ id: "thumbnails", label: "Thumbnails", keywords: "GET thumb image jpeg size /api/thumbs thumbs" },
			{ id: "streaming", label: "Streaming", keywords: "GET HLS video stream master playlist segment /api/stream" },
			{ id: "shares-read", label: "Shares", keywords: "GET list share link count by-path /api/shares" },
			{ id: "trash-read", label: "Trash", keywords: "GET list trash count deleted /api/trash" },
			{ id: "versions-read", label: "Versions", keywords: "GET list version history /api/versions" },
			{ id: "storage", label: "Storage", keywords: "GET disk usage space /api/storage" },
		],
	},
	{
		label: "Upload",
		scope: "upload",
		sections: [
			{ id: "check-conflicts", label: "Check Conflicts", keywords: "POST conflict upload exists /api/files/check-conflicts" },
			{ id: "mkdir", label: "Make Directory", keywords: "POST mkdir create folder /api/files/mkdir" },
			{ id: "upload", label: "Upload (tus)", keywords: "POST PATCH tus resumable file upload HEAD DELETE /api/upload" },
		],
	},
	{
		label: "Full",
		scope: "full",
		sections: [
			{ id: "rename", label: "Rename", keywords: "POST rename file name /api/files/rename" },
			{ id: "move", label: "Move", keywords: "POST move destination /api/files/move" },
			{ id: "copy", label: "Copy", keywords: "POST copy duplicate /api/files/copy" },
			{ id: "delete", label: "Delete", keywords: "DELETE remove permanent trash /api/files" },
			{ id: "shares-write", label: "Create Share", keywords: "POST share link create password expiry /api/shares" },
			{ id: "shares-delete", label: "Delete Share", keywords: "DELETE revoke share /api/shares" },
			{ id: "trash-write", label: "Trash Operations", keywords: "POST DELETE restore purge empty /api/trash check-restore-conflicts" },
			{ id: "versions-write", label: "Version Operations", keywords: "POST DELETE restore version /api/versions" },
		],
	},
];

export const allSections: Section[] = [...overview, ...groups.flatMap((g) => g.sections)];

export const scopeColors = {
	read: "bg-muted text-muted-foreground",
	upload: "bg-accent-brand-dim text-accent-brand",
	full: "bg-destructive/15 text-destructive",
} as const;

export function matchesFilter(s: Section, query: string): boolean {
	const q = query.trim().toLowerCase();
	if (!q) return true;
	return s.label.toLowerCase().includes(q) || (s.keywords?.toLowerCase().includes(q) ?? false);
}
