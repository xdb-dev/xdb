import { readFileSync } from "node:fs";
import { experimental_AstroContainer as AstroContainer } from "astro/container";
import { describe, expect, it } from "vitest";

import Anatomy from "./components/figures/Anatomy.astro";
import { uri } from "./figures/parts";

const read = (path: string) => readFileSync(new URL(path, import.meta.url), "utf8");
const payloads = (text: string) =>
  [...text.replaceAll(/\{"([{}])"\}/g, "$1").matchAll(/--json '([^']*)'/g)].map((m) => m[1]);

describe("landing page", () => {
  it("uses valid JSON payloads in the landing page and get-started guide", () => {
    const page = payloads(read("./pages/index.astro"));
    const guide = payloads(read("./content/docs/start.mdx"));

    expect(page.length).toBeGreaterThanOrEqual(2);
    expect(guide.length).toBeGreaterThanOrEqual(2);
    for (const raw of [...page, ...guide]) {
      expect(() => JSON.parse(raw)).not.toThrow();
    }
  });
});

describe("Anatomy text", () => {
  it("gives screen readers the callouts, not one image", async () => {
    const container = await AstroContainer.create();
    const html = await container.renderToString(Anatomy, {
      props: { alt: "a URI", parts: uri.parts, groups: uri.groups },
    });

    expect(html).not.toContain('role="img"');
    expect(html).toMatch(/class="an-line[^"]*"[^>]*aria-hidden="true"/);
  });
});
