import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import ts from 'typescript';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');
const srcRoot = path.join(root, 'internal/ui/src');
const webRoot = path.join(root, 'internal/ui/web');
const configPath = path.join(root, 'tsconfig.app.json');

const ALLOWED_LAYERS = {
  contracts: new Set(['contracts']),
  core: new Set(['contracts', 'core']),
  grid: new Set(['contracts', 'core', 'grid']),
  features: new Set(['contracts', 'core', 'grid', 'features']),
  editing: new Set(['contracts', 'core', 'grid', 'editing']),
  analysis: new Set(['contracts', 'core', 'grid', 'analysis']),
  app: new Set(['contracts', 'core', 'grid', 'features', 'editing', 'analysis', 'app']),
};

function toRel(filePath) {
  return path.relative(root, filePath).split(path.sep).join('/');
}

function layerOf(relPath) {
  const prefix = 'internal/ui/src/';
  if (!relPath.startsWith(prefix)) return null;
  const sub = relPath.slice(prefix.length);
  const slash = sub.indexOf('/');
  return slash < 0 ? null : sub.slice(0, slash);
}

function readProgram() {
  const readResult = ts.readConfigFile(configPath, ts.sys.readFile);
  if (readResult.error) {
    throw new Error(ts.flattenDiagnosticMessageText(readResult.error.messageText, '\n'));
  }
  const parsed = ts.parseJsonConfigFileContent(readResult.config, ts.sys, root);
  if (parsed.errors.length > 0) {
    const details = parsed.errors
      .map((diag) => ts.flattenDiagnosticMessageText(diag.messageText, '\n'))
      .join('\n');
    throw new Error(`Invalid tsconfig.app.json:\n${details}`);
  }
  return {
    options: parsed.options,
    program: ts.createProgram({ rootNames: parsed.fileNames, options: parsed.options }),
  };
}

const EXPECTED_DIST_FILES = new Set(['app.js', 'storage-recovery.js']);

function checkLegacyWebFiles(errors) {
  for (const entry of fs.readdirSync(webRoot, { withFileTypes: true })) {
    if (entry.isDirectory()) {
      if (entry.name !== 'dist') {
        errors.push(`Unexpected directory in internal/ui/web: ${entry.name}`);
      } else {
        const distEntries = fs.readdirSync(path.join(webRoot, 'dist'), { withFileTypes: true });
        const seen = new Set();
        for (const distEntry of distEntries) {
          if (distEntry.isDirectory() || !EXPECTED_DIST_FILES.has(distEntry.name)) {
            errors.push(`Unexpected artifact in internal/ui/web/dist: ${distEntry.name}`);
          } else {
            seen.add(distEntry.name);
          }
        }
        for (const expected of EXPECTED_DIST_FILES) {
          if (!seen.has(expected)) {
            errors.push(`Missing built artifact in internal/ui/web/dist: ${expected}`);
          }
        }
      }
      continue;
    }
    if (entry.name.endsWith('.js') || entry.name.endsWith('.cjs')) {
      errors.push(`Legacy script file must be removed from internal/ui/web: ${entry.name}`);
    }
  }
}

function isContractsAllowedStatement(stmt) {
  if (ts.isInterfaceDeclaration(stmt) || ts.isTypeAliasDeclaration(stmt)) return true;
  if (ts.isImportDeclaration(stmt)) return Boolean(stmt.importClause?.isTypeOnly);
  if (ts.isExportDeclaration(stmt)) return Boolean(stmt.isTypeOnly);
  if (ts.isEmptyStatement(stmt)) return true;
  if (ts.canHaveModifiers(stmt)) {
    const mods = ts.getModifiers(stmt);
    if (mods?.some((m) => m.kind === ts.SyntaxKind.DeclareKeyword)) return true;
  }
  return false;
}

function main() {
  const errors = [];
  checkLegacyWebFiles(errors);

  const { program, options } = readProgram();
  const graph = new Map();

  for (const sourceFile of program.getSourceFiles()) {
    if (sourceFile.isDeclarationFile) continue;
    const abs = path.resolve(sourceFile.fileName);
    if (!abs.startsWith(srcRoot)) continue;
    const rel = toRel(abs);
    const layer = layerOf(rel);
    if (!layer || !Object.hasOwn(ALLOWED_LAYERS, layer)) {
      errors.push(`${rel}: file is outside registered layers (${Object.keys(ALLOWED_LAYERS).join(', ')})`);
      continue;
    }

    const text = sourceFile.getFullText();
    if (rel !== 'internal/ui/src/app/runtime-bridge.ts') {
      const globalMatch = /\b(?:window|globalThis|self)\.ExcelLens\w*/.exec(text);
      if (globalMatch) {
        errors.push(`${rel}: forbidden global namespace access "${globalMatch[0]}" (use ES module imports)`);
      }
    }
    const suppressMatch = /@ts-(?:ignore|expect-error|nocheck)|eslint-disable/.exec(text);
    if (suppressMatch) {
      errors.push(`${rel}: forbidden static-check suppression "${suppressMatch[0]}"`);
    }

    if (layer === 'contracts') {
      for (const stmt of sourceFile.statements) {
        if (!isContractsAllowedStatement(stmt)) {
          errors.push(`${rel}: contracts layer must contain only type declarations and type-only imports/exports`);
          break;
        }
      }
    }

    const deps = new Set();
    graph.set(rel, deps);

    const recordImport = (spec, isTypeOnly) => {
      if (!spec.startsWith('.')) {
        errors.push(`${rel}: non-relative import "${spec}" is not allowed in browser production code`);
        return;
      }
      const mod = ts.resolveModuleName(spec, abs, options, ts.sys);
      const resolved = mod.resolvedModule
        ? path.resolve(mod.resolvedModule.resolvedFileName)
        : path.resolve(path.dirname(abs), spec);
      const targetRel = toRel(resolved);
      const targetLayer = layerOf(targetRel);
      if (!targetLayer || !ALLOWED_LAYERS[layer].has(targetLayer)) {
        errors.push(`${rel}: illegal cross-layer import "${rel}" (${layer}) -> "${targetRel}" (${targetLayer ?? 'unknown'})`);
      }
      if (layer === 'contracts' && !isTypeOnly) {
        errors.push(`${rel}: contracts layer may only use type-only imports/exports ("${spec}")`);
      }
      deps.add(targetRel);
    };

    const visit = (node) => {
      if (
        (ts.isImportDeclaration(node) || ts.isExportDeclaration(node)) &&
        node.moduleSpecifier &&
        ts.isStringLiteral(node.moduleSpecifier)
      ) {
        const isTypeOnly =
          (ts.isImportDeclaration(node) && Boolean(node.importClause?.isTypeOnly)) ||
          (ts.isExportDeclaration(node) && Boolean(node.isTypeOnly));
        recordImport(node.moduleSpecifier.text, isTypeOnly);
      } else if (
        ts.isCallExpression(node) &&
        node.expression.kind === ts.SyntaxKind.ImportKeyword
      ) {
        const arg = node.arguments[0];
        if (!arg || !ts.isStringLiteralLike(arg)) {
          errors.push(`${rel}: non-literal dynamic import() is not allowed in browser production code`);
        } else {
          recordImport(arg.text, false);
        }
      } else if (
        ts.isImportTypeNode(node) &&
        ts.isLiteralTypeNode(node.argument) &&
        ts.isStringLiteral(node.argument.literal)
      ) {
        recordImport(node.argument.literal.text, true);
      }
      ts.forEachChild(node, visit);
    };
    visit(sourceFile);
  }

  // Detect any circular dependency (including type-level cycles for strict DAG discipline).
  const state = new Map(); // 0=unvisited, 1=visiting, 2=done
  const stack = [];
  const dfs = (node) => {
    state.set(node, 1);
    stack.push(node);
    for (const next of graph.get(node) ?? []) {
      const nextState = state.get(next) ?? 0;
      if (nextState === 1) {
        const idx = stack.indexOf(next);
        const cycle = [...stack.slice(idx), next].join(' -> ');
        errors.push(`Circular dependency detected: ${cycle}`);
      } else if (nextState === 0 && graph.has(next)) {
        dfs(next);
      }
    }
    stack.pop();
    state.set(node, 2);
  };
  for (const node of [...graph.keys()].sort()) {
    if ((state.get(node) ?? 0) === 0) {
      dfs(node);
    }
  }

  if (errors.length > 0) {
    for (const err of errors) {
      console.error(`ARCH FAIL: ${err}`);
    }
    process.exitCode = 1;
    return;
  }
  console.log(`PASS: frontend architecture check (${graph.size} production TS modules, 0 cycles, 0 layer violations)`);
}

main();
