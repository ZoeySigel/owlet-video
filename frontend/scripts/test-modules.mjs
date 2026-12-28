import { after } from "node:test";
import { mkdtempSync, readFileSync, writeFileSync, rmSync } from "node:fs";
import { join } from "node:path";
import { createRequire } from "node:module";
import ts from "typescript";

// Compile only the modules under test. Keep them under node_modules so they
// resolve the same locked dependencies as the web build (including spark-md5).
export function compile(...names) {
  const dir = mkdtempSync(new URL("../node_modules/.owlet-test-", import.meta.url));
  after(() => rmSync(dir, { recursive: true, force: true }));
  for (const name of names) {
    const source = readFileSync(new URL(`../src/${name}.ts`, import.meta.url), "utf8");
    const { outputText } = ts.transpileModule(source, {
      compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2020, esModuleInterop: true },
    });
    writeFileSync(join(dir, name + ".js"), outputText);
  }
  const load = createRequire(import.meta.url);
  return name => load(join(dir, name + ".js"));
}
