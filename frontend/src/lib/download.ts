import { toast } from "svelte-sonner";
import { getZipDownloadUrl, prepareZip, zipLimitMessage } from "#lib/api/files.ts";

// nginx refuses request lines over 8 KB
const MAX_URL = 4000;

export function startDownload(url: string, name: string) {
	const a = document.createElement("a");
	a.href = url;
	a.download = name;
	a.target = "_blank";
	document.body.appendChild(a);
	a.click();
	document.body.removeChild(a);
}

// Download paths as one zip, or say why not
export async function downloadZip(paths: string[]) {
	const tooMany = zipLimitMessage(paths);
	if (tooMany) {
		toast.error(tooMany);
		return;
	}
	let url = getZipDownloadUrl(paths);
	if (url.length > MAX_URL) {
		try {
			url = await prepareZip(paths);
		} catch (e) {
			toast.error(e instanceof Error ? e.message : "Download failed");
			return;
		}
	}
	startDownload(url, "");
}
