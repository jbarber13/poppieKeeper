import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';

export default defineConfig({
	site: 'https://poppie-docs.fly.dev',
	integrations: [
		starlight({
			title: 'Poppie',
			social: [
				{ icon: 'github', label: 'GitHub', href: 'https://github.com/gfx-labs/poppie-oracle' },
			],
			pagination: false,
			pagefind: false,
			sidebar: [
				{ label: 'Overview', link: '/' },
				{ label: 'Architecture', link: '/architecture/' },
				{ label: 'Smart Contracts', link: '/contracts/' },
				{ label: 'Keeper', link: '/keeper/' },
				{ label: 'Assets & Sessions', link: '/assets-sessions/' },
				{ label: 'Infrastructure', link: '/infrastructure/' },
				{ label: 'Alerting', link: '/alerting/' },
			{ label: 'FAQ', link: '/faq/' },
			],
			customCss: ['./src/styles/custom.css'],
		}),
	],
});
