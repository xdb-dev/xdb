// Records the terminal replay on the landing page. The script runs each
// chapter directly against a built cmd/xdb binary with --store pointed at
// a fresh temporary directory, then writes the commands, their output, and
// their exit codes to site/public/demo.json.
//
//   node site/scripts/record-demo.mjs <path to xdb>
//
// `make site-demo` builds the binary and runs this script.

import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";

if (!process.argv[2]) {
  console.error("usage: node site/scripts/record-demo.mjs <path to xdb>");
  process.exit(2);
}

const xdb = resolve(process.argv[2]);
const out = new URL("../public/demo.json", import.meta.url);

const json = (value) => `${JSON.stringify(value, null, 2)}\n`;
const ndjson = (rows) => `${rows.map((row) => JSON.stringify(row)).join("\n")}\n`;

const PAPERS_V1 = {
  name: "papers",
  fields: {
    title: { type: "string", required: true },
    year: { type: "int", required: true },
  },
  edges: {
    cites: { target: "papers" },
  },
};

const PAPERS_V2 = {
  name: "papers",
  fields: {
    title: { type: "string", required: true },
    year: { type: "int", required: true },
    venue: { type: "string", indexed: true },
  },
  edges: {
    cites: { target: "papers" },
  },
};

const CITATIONS_SEED = [
  { op: "put", uri: "papers/codd-1970", data: { title: "A Relational Model of Data", year: 1970 } },
  { op: "put", uri: "papers/sequel-1974", data: { title: "SEQUEL: A Structured English Query Language", year: 1974 } },
  { op: "put", uri: "papers/postgres-1986", data: { title: "The Design of POSTGRES", year: 1986 } },
  { op: "link", src: "papers/sequel-1974", edge: "cites", dst: "papers/codd-1970", props: { section: "1" } },
  { op: "link", src: "papers/postgres-1986", edge: "cites", dst: "papers/codd-1970", props: { section: "2" } },
];

// On a terminal, xdb prints tables. This script runs without a terminal,
// so a step with `tty` adds "-o table" to get the output a person sees.
// The replay shows the command without the flag.
const EPISODES = [
  {
    id: "issues",
    label: "Issue tracker",
    title: "Model issues, blockers, and filters",
    files: () => ({}),
    steps: [
      {
        note: "Declare typed fields with defaults and a self-referential blocks edge.",
        cmd: `xdb schemas create --uri issues --json '{"fields":{"title":{"type":"string","required":true},"state":{"type":"string","default":"open","indexed":true},"priority":{"type":"int","default":2}},"edges":{"blocks":{"target":"issues"}}}'`,
        tty: true,
      },
      {
        note: "Write three issues. Omitted state takes its schema default.",
        cmd: `xdb put --uri issues/i-1 --json '{"title":"Per-namespace SQLite files","priority":1}'`,
        tty: true,
      },
      {
        cmd: `xdb put --uri issues/i-2 --json '{"title":"Declarative schema diff","priority":1}'`,
        tty: true,
      },
      {
        cmd: `xdb put --uri issues/i-3 --json '{"title":"CLI batch transactions","priority":2}'`,
        tty: true,
      },
      {
        note: "Link a blocking chain: i-1 blocks i-2, and i-2 blocks i-3.",
        cmd: "xdb link --src issues/i-1 --edge blocks --dst issues/i-2",
        tty: true,
      },
      {
        cmd: "xdb link --src issues/i-2 --edge blocks --dst issues/i-3",
        tty: true,
      },
      {
        note: "Walk every transitive blocker from i-1 with cycle-safe minimum depth.",
        cmd: "xdb walk --uri issues/i-1 --edge blocks",
        tty: true,
      },
      {
        note: "Filter open priority-1 issues with a JSON query.",
        cmd: `xdb ls --uri issues --filter '{"state":"open","priority":{"lte":1}}' --order title`,
        tty: true,
      },
    ],
  },
  {
    id: "migrations",
    label: "Citations & migrations",
    title: "Evolve schemas and link citations",
    files: () => ({
      "schemas/papers.json": json(PAPERS_V1),
      "schemas-v2/papers.json": json(PAPERS_V2),
      "seed.ndjson": ndjson(CITATIONS_SEED),
    }),
    steps: [
      {
        note: "Apply a declarative schema directory to the store.",
        cmd: "cat schemas/papers.json",
      },
      {
        cmd: "xdb schema apply --dir schemas",
        tty: true,
      },
      {
        note: "Load papers and citation edges together in one atomic transaction.",
        cmd: "cat seed.ndjson",
      },
      {
        cmd: "cat seed.ndjson | xdb batch -",
        tty: true,
      },
      {
        note: "Add an indexed venue field and inspect the generated SQL migration plan.",
        cmd: "xdb schema diff --dir schemas-v2 -o json",
      },
      {
        cmd: "xdb schema apply --dir schemas-v2",
        tty: true,
      },
      {
        note: "List inbound citations to Codd (1970) with edge properties and hydrated records.",
        cmd: "xdb links --uri papers/codd-1970 --edge papers.cites --in --include-records",
        tty: true,
      },
    ],
  },
  {
    id: "namespaces",
    label: "Namespaces & KV",
    title: "Isolate namespaces and KV prefs",
    files: () => ({}),
    steps: [
      {
        note: "Create a strict schema in the default namespace.",
        cmd: `xdb schemas create --uri posts --json '{"fields":{"title":{"type":"string","required":true}}}'`,
        tty: true,
      },
      {
        note: "Create a KV schema in the isolated workspace namespace.",
        cmd: "xdb schemas create --uri xdb://workspace/prefs --mode kv",
        tty: true,
      },
      {
        note: "Patch dotted keys onto a record without declaring columns upfront.",
        cmd: `xdb patch --uri xdb://workspace/prefs/u-1 --json '{"theme":"dark","editor.tab_size":2}'`,
        tty: true,
      },
      {
        note: "Patch one more key; existing keys stay intact and _version increments.",
        cmd: `xdb patch --uri xdb://workspace/prefs/u-1 --json '{"editor.wrap":true}'`,
        tty: true,
      },
      {
        note: "Read a single attribute directly with #attr.",
        cmd: "xdb get --uri 'xdb://workspace/prefs/u-1#editor.tab_size' -o json",
      },
      {
        note: "List every namespace in the store. On SQLite, each namespace is its own .db file.",
        cmd: "xdb ls",
        tty: true,
      },
    ],
  },
];

function record(episode) {
  const dir = mkdtempSync(join(tmpdir(), "xdb-demo-"));
  const store = join(dir, "store");
  const env = {
    ...process.env,
    HOME: dir,
    XDB_STORE: store,
    PATH: `${dirname(xdb)}:${process.env.PATH}`,
  };

  const withStore = (cmd) =>
    cmd.startsWith("xdb ") ? `xdb --store "${store}" ${cmd.slice(4)}` : cmd;

  const sh = (cmd) => {
    const result = spawnSync("/bin/sh", ["-c", `${cmd} 2>&1`], {
      cwd: dir,
      env,
      encoding: "utf8",
    });
    return { text: result.stdout, exit: result.status ?? 1 };
  };

  const tidy = (text) =>
    text
      .replaceAll(`/private${store}`, "~/.xdb/data")
      .replaceAll(store, "~/.xdb/data")
      .replaceAll(`/private${dir}`, "~")
      .replaceAll(dir, "~");

  const steps = [];

  try {
    for (const [name, content] of Object.entries(episode.files())) {
      const target = join(dir, name);
      mkdirSync(dirname(target), { recursive: true });
      writeFileSync(target, content);
    }

    for (const step of episode.steps) {
      const base = withStore(step.cmd);
      const run = step.tty ? `${base} -o table` : base;
      const { text, exit } = sh(run);
      const want = step.exit ?? 0;
      if (exit !== want) {
        throw new Error(`${episode.id}: "${run}" exited with ${exit}, not ${want}:\n${text}`);
      }

      steps.push({
        ...(step.note ? { note: step.note } : {}),
        cmd: step.cmd,
        out: tidy(text),
        exit,
      });
    }
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }

  return {
    id: episode.id,
    label: episode.label,
    title: episode.title,
    steps,
  };
}

const episodes = EPISODES.map(record);
writeFileSync(out, `${JSON.stringify({ episodes }, null, 2)}\n`);

const count = episodes.reduce((n, e) => n + e.steps.length, 0);
console.log(`wrote ${episodes.length} sessions, ${count} steps, to site/public/demo.json`);
