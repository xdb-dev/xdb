// The parts of the figures that more than one page draws. The landing page
// and the guides import them, so the two pages show the same figure.
import type { ComponentProps } from "astro/types";
import type Anatomy from "../components/figures/Anatomy.astro";

type Parts = ComponentProps<typeof Anatomy>["parts"];

// An XDB URI: namespace, schema, record ID, and optional attribute.
export const uri: { parts: Parts; groups: ComponentProps<typeof Anatomy>["groups"] } = {
  groups: [{ id: "path", label: "address = namespace / schema / record" }],
  parts: [
    { text: "xdb://", hue: "muted" },
    { text: "billing", hue: "ns", label: "namespace", sub: "its own SQLite file or Postgres database", group: "path" },
    { text: "/", hue: "muted", group: "path" },
    { text: "posts", hue: "schema", label: "schema", sub: "strict table, KV, or edges", row: 1, group: "path" },
    { text: "/", hue: "muted", group: "path" },
    { text: "p-1", hue: "id", label: "id", sub: "record key + _version", group: "path" },
    { text: "#", hue: "muted" },
    { text: "title", hue: "attr", label: "attr", sub: "column or dotted KV key", row: 1 },
  ],
};

// Alias kept for existing figure and landing tests.
export const tuple = uri;

// The grammar of a direct CLI command.
export const grammar: Parts = [
  { text: "xdb " },
  { text: "<verb>", hue: "accent", label: "direct verb", sub: "put · get · ls · link · batch · watch" },
  { text: " " },
  { text: "--uri <URI>", hue: "schema", label: "explicit flags", sub: "or --src / --edge / --dst", row: 1 },
  { text: " " },
  { text: "[--filter JSON]", hue: "ns", label: "JSON query", sub: "eq · in · gte · $or · $not" },
  { text: " " },
  { text: "[--json | -]", hue: "val", label: "payload", sub: "flag, --file, or stdin '-'", row: 1 },
  { text: " " },
  { text: "[-o FMT]", hue: "muted", label: "output", sub: "table on tty, json on pipe" },
];
