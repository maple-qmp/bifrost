import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import ProviderIcons, { RenderProviderIcon, resolveProviderIconKey, type ProviderIconType } from "./icons";

describe("resolveProviderIconKey", () => {
	it("resolves a provider that has a mark of its own", () => {
		expect(resolveProviderIconKey("openai")).toBe("openai");
	});

	it("falls back to the base provider type for a custom provider", () => {
		expect(resolveProviderIconKey("my-gateway", "openai")).toBe("openai");
	});

	it("returns undefined for a provider with no mark and no base type", () => {
		expect(resolveProviderIconKey("my-gateway")).toBeUndefined();
	});

	// `in` walks the prototype chain, so inherited keys look like real icon entries and
	// RenderProviderIcon then calls a non-component as a component.
	it("does not treat inherited object keys as icons", () => {
		for (const inherited of ["__proto__", "constructor", "toString", "hasOwnProperty", "valueOf"]) {
			expect(resolveProviderIconKey(inherited), inherited).toBeUndefined();
		}
	});

	it("does not resolve an inherited key reached through the base provider type", () => {
		expect(resolveProviderIconKey("my-gateway", "constructor")).toBeUndefined();
	});
});

describe("ProviderIcons.codebuddy", () => {
	it("renders a 24x24 SVG mark without inline dimension styles", () => {
		const markup = renderToStaticMarkup(createElement(ProviderIcons.codebuddy, { size: "sm", className: "h-4 w-4 shrink-0" }));
		expect(markup.startsWith("<svg")).toBe(true);
		expect(markup).not.toContain("<span");
		expect(markup).toContain('viewBox="0 0 24 24"');
		expect(markup).toContain('aria-label="CodeBuddy"');
		expect(markup).toContain("<title>CodeBuddy</title>");
		expect(markup).not.toMatch(/style="/);
	});

	it("preserves caller size utility classes via RenderProviderIcon without inline style overrides", () => {
		const markup = renderToStaticMarkup(
			createElement(RenderProviderIcon, { provider: "codebuddy", size: "sm", className: "h-4 w-4 shrink-0" }),
		);
		expect(markup.startsWith("<svg")).toBe(true);
		expect(markup).toContain("h-4 w-4 shrink-0");
		expect(markup).not.toMatch(/style="/);
	});

	it("ensures every provider icon renders an svg or img without inline width or height styles", () => {
		for (const key of Object.keys(ProviderIcons) as ProviderIconType[]) {
			const markup = renderToStaticMarkup(createElement(ProviderIcons[key], { size: "sm", className: "h-4 w-4" }));
			expect(markup, key).toMatch(/<(svg|img)\b/);
			expect(markup, key).not.toContain("<span");
			expect(markup, key).not.toContain("<div");
			expect(markup, key).not.toMatch(/style="(?:[^"]*;)?\s*(?:width|height)\s*:/);
		}
	});
});

describe("ProviderIcons.doubaowork", () => {
	it("resolves doubaowork to its own icon key", () => {
		expect(resolveProviderIconKey("doubaowork")).toBe("doubaowork");
	});

	it("renders a 24x24 SVG mark without inline dimension styles", () => {
		const markup = renderToStaticMarkup(createElement(ProviderIcons.doubaowork, { size: "sm", className: "h-4 w-4 shrink-0" }));
		expect(markup.startsWith("<svg")).toBe(true);
		expect(markup).toContain('viewBox="0 0 24 24"');
		expect(markup).toContain('aria-label="Doubao Work"');
		expect(markup).toContain("<title>Doubao Work</title>");
		expect(markup).not.toMatch(/style="/);
	});
});

describe("ProviderIcons.qwenwork", () => {
	it("resolves qwenwork to its own icon key", () => {
		expect(resolveProviderIconKey("qwenwork")).toBe("qwenwork");
	});

	it("renders a 24x24 SVG mark without inline dimension styles", () => {
		const markup = renderToStaticMarkup(createElement(ProviderIcons.qwenwork, { size: "sm", className: "h-4 w-4 shrink-0" }));
		expect(markup.startsWith("<svg")).toBe(true);
		expect(markup).not.toContain("<span");
		expect(markup).toContain('viewBox="0 0 24 24"');
		expect(markup).toContain('aria-label="QwenWork"');
		expect(markup).toContain("<title>QwenWork</title>");
		expect(markup).not.toMatch(/style="/);
	});

	it("preserves caller size utility classes via RenderProviderIcon without inline style overrides", () => {
		const markup = renderToStaticMarkup(
			createElement(RenderProviderIcon, { provider: "qwenwork", size: "sm", className: "h-4 w-4 shrink-0" }),
		);
		expect(markup.startsWith("<svg")).toBe(true);
		expect(markup).toContain("h-4 w-4 shrink-0");
		expect(markup).not.toMatch(/style="/);
	});
});