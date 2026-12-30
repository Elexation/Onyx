import { sveltekit } from '@sveltejs/kit/vite';
import adapter from '@sveltejs/adapter-static';
import tailwindcss from '@tailwindcss/vite';
import { cpSync } from 'node:fs';
import { defineConfig } from 'vite';

// PDF.js loads its image decoders, character maps and fonts by URL at runtime
for (const dir of ['wasm', 'cmaps', 'standard_fonts', 'iccs']) {
	cpSync(`node_modules/pdfjs-dist/${dir}`, `static/pdfjs/${dir}`, { recursive: true });
}

export default defineConfig({
	plugins: [
		tailwindcss(),
		sveltekit({
			adapter: adapter({
				fallback: 'index.html'
			})
		})
	],
	server: {
		proxy: {
			'/api': {
				target: 'http://localhost:8080',
			}
		}
	}
});
