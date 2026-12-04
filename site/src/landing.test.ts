import { readFileSync } from "node:fs";
import { experimental_AstroContainer as AstroContainer } from "astro/container";
import { describe, expect, it } from "vitest";

import Anatomy from "./components/figures/Anatomy.astro";
import { tuple } from "./figures/parts";

const read = (path: string) => readFileSync(new URL(path, import.meta.url), "utf8");
const payloads = (text: string) => text.replaceAll(/\{"([{}])"\}/g, "$1").match(/--json '[^']*'/g) ?? [];

describe("landing page", () => {
  it("creates the schema and the record of the get-started guide", () => {
    const page = payloads(read("./pages/index.astro"));
    const guide = payloads(read("./content/docs/start.md"));

    expect(page).toHaveLength(2);
    expect(guide).toEqual(expect.arrayContaining(page));
  });
});

describe("Anatomy text", () => {
  it("gives screen readers the callouts, not one image", async () => {
    const container = await AstroContainer.create();
    const html = await container.renderToString(Anatomy, {
      props: { alt: "a tuple", parts: tuple.parts, groups: tuple.groups },
    });

    expect(html).not.toContain('role="img"');
    expect(html).toMatch(/class="an-line[^"]*"[^>]*aria-hidden="true"/);
  });
});
