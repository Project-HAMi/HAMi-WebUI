import assert from 'node:assert/strict';
import { readdirSync, readFileSync } from 'node:fs';
import { join, relative, resolve } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import * as TDesign from 'tdesign-vue-next';

const srcRoot = resolve(fileURLToPath(new URL('..', import.meta.url)));
const pluginFile = join(srcRoot, 'plugins', 'tdesign.js');

const SOURCE_EXTENSIONS = new Set(['.vue', '.js', '.jsx', '.mjs']);

const toKebabCase = (name) =>
  name
    .replace(/([a-z0-9])([A-Z])/g, '$1-$2')
    .replace(/([A-Z])([A-Z][a-z])/g, '$1-$2')
    .toLowerCase();

const collectSourceFiles = (dir, out = []) => {
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const fullPath = join(dir, entry.name);
    if (entry.isDirectory()) {
      collectSourceFiles(fullPath, out);
      continue;
    }
    if (!entry.isFile() || entry.name.includes('.test.')) {
      continue;
    }
    const extIdx = entry.name.lastIndexOf('.');
    if (extIdx !== -1 && SOURCE_EXTENSIONS.has(entry.name.slice(extIdx))) {
      out.push(fullPath);
    }
  }
  return out;
};

const parseIdentifierList = (block) =>
  block
    .split(',')
    .map((item) => item.replace(/\/\/[^\n]*/g, '').replace(/\/\*[\s\S]*?\*\//g, '').trim())
    .filter(Boolean);

const parsePluginRegistration = (source) => {
  const importMatch = source.match(/import\s*\{([^}]*)\}\s*from\s*['"]tdesign-vue-next['"];?/);
  assert.ok(importMatch, 'tdesign.js must import named exports from tdesign-vue-next');

  const pluginsMatch = source.match(/const\s+TDESIGN_PLUGINS\s*=\s*\[([^\]]*)\];/);
  assert.ok(pluginsMatch, 'tdesign.js must declare TDESIGN_PLUGINS array');

  return {
    imports: parseIdentifierList(importMatch[1]),
    plugins: parseIdentifierList(pluginsMatch[1]),
    hasStyleImport: /import\s+['"]tdesign-vue-next\/es\/style\/index\.css['"];?/.test(source),
  };
};

const inspectRegisteredPlugins = (pluginNames) => {
  const registeredTags = new Set();
  const registeredDirectives = new Set();
  const registeredGlobals = new Set();
  const pluginCapabilities = new Map();

  for (const name of pluginNames) {
    const plugin = TDesign[name];
    assert.ok(plugin && typeof plugin.install === 'function', `Unknown or non-installable TDesign export: ${name}`);

    const tags = new Set();
    const directives = new Set();
    const globals = new Set();
    const globalProperties = {};
    const app = {
      _context: {},
      config: { globalProperties },
      component(componentName) {
        if (typeof componentName === 'string') {
          tags.add(toKebabCase(componentName));
        }
        return app;
      },
      directive(directiveName) {
        if (typeof directiveName === 'string') {
          directives.add(directiveName);
        }
        return app;
      },
      use(nested) {
        if (nested && typeof nested.install === 'function') {
          nested.install(app);
        }
        return app;
      },
    };

    plugin.install(app);
    for (const prop of Object.keys(globalProperties)) {
      globals.add(prop);
    }

    for (const tag of tags) registeredTags.add(tag);
    for (const dir of directives) registeredDirectives.add(dir);
    for (const prop of globals) registeredGlobals.add(prop);
    pluginCapabilities.set(name, { tags, directives, globals });
  }

  return { registeredTags, registeredDirectives, registeredGlobals, pluginCapabilities };
};

const KNOWN_TDESIGN_TAGS = new Set(
  Object.entries(TDesign)
    .filter(([key, value]) => /^[A-Z]/.test(key) && value && typeof value.install === 'function' && !key.endsWith('Plugin'))
    .map(([key]) => toKebabCase(`T${key}`)),
);

const collectLocalTDesignBindings = (content) => {
  const localNames = new Set();
  const directPlugins = new Set();
  const importRe = /import\s*\{([^}]*)\}\s*from\s*['"]tdesign-vue-next['"];?/g;
  for (const match of content.matchAll(importRe)) {
    for (const spec of parseIdentifierList(match[1])) {
      const aliasMatch = spec.match(/^(\w+)\s+as\s+(\w+)$/);
      const imported = aliasMatch ? aliasMatch[1] : spec;
      const local = aliasMatch ? aliasMatch[2] : spec;
      localNames.add(local);
      if (imported.endsWith('Plugin')) {
        directPlugins.add(imported);
      }
    }
  }
  return { localNames, directPlugins };
};

test('selective TDesign registration covers every component, directive, and plugin used across web src', () => {
  const pluginSource = readFileSync(pluginFile, 'utf8');
  const { imports, plugins, hasStyleImport } = parsePluginRegistration(pluginSource);

  assert.equal(hasStyleImport, true, 'tdesign.js must keep the TDesign base stylesheet import');
  assert.equal(new Set(plugins).size, plugins.length, 'TDESIGN_PLUGINS must not contain duplicate entries');
  assert.deepEqual(
    [...imports].sort(),
    [...plugins].sort(),
    'Named tdesign-vue-next imports in tdesign.js must match TDESIGN_PLUGINS 1:1',
  );

  const { registeredTags, registeredDirectives, registeredGlobals, pluginCapabilities } =
    inspectRegisteredPlugins(plugins);
  const registeredPluginSet = new Set(plugins);

  const usedTags = new Map();
  const usedDirectives = new Map();
  const usedGlobals = new Map();
  const usedDirectPlugins = new Map();

  const recordUsage = (map, key, file) => {
    if (!map.has(key)) map.set(key, new Set());
    map.get(key).add(file);
  };

  for (const filePath of collectSourceFiles(srcRoot)) {
    if (filePath === pluginFile) continue;
    const rel = relative(srcRoot, filePath).replace(/\\/g, '/');
    const raw = readFileSync(filePath, 'utf8');
    const content = raw.replace(/<!--[\s\S]*?-->/g, '');
    const { localNames, directPlugins } = collectLocalTDesignBindings(content);

    for (const pluginName of directPlugins) {
      recordUsage(usedDirectPlugins, pluginName, rel);
    }

    for (const match of content.matchAll(/(?<![\w$])<(t-[a-z0-9-]+)(?=[\s/>]|$)/g)) {
      recordUsage(usedTags, match[1], rel);
    }

    for (const match of content.matchAll(/(?<![\w$])<(T[A-Z][A-Za-z0-9]*)(?=[\s/>]|$)/g)) {
      const pascalName = match[1];
      const tag = toKebabCase(pascalName);
      if (!localNames.has(pascalName) && KNOWN_TDESIGN_TAGS.has(tag)) {
        recordUsage(usedTags, tag, rel);
      }
    }

    for (const match of content.matchAll(/resolveComponent\(\s*['"](t-[a-z0-9-]+|T[A-Z][A-Za-z0-9]*)['"]\s*\)/g)) {
      recordUsage(usedTags, toKebabCase(match[1]), rel);
    }

    if (/\bv-loading\b/.test(content)) {
      recordUsage(usedDirectives, 'loading', rel);
    }

    for (const match of content.matchAll(/\B(\$(?:message|dialog|notify|loading))\b/g)) {
      recordUsage(usedGlobals, match[1], rel);
    }
  }

  const missingTags = [...usedTags.entries()]
    .filter(([tag]) => !registeredTags.has(tag))
    .map(([tag, files]) => `${tag} (${[...files].sort().join(', ')})`);
  assert.deepEqual(missingTags, [], `Unregistered TDesign tags found in web src: ${missingTags.join('; ')}`);

  const missingDirectives = [...usedDirectives.entries()]
    .filter(([dir]) => !registeredDirectives.has(dir))
    .map(([dir, files]) => `v-${dir} (${[...files].sort().join(', ')})`);
  assert.deepEqual(
    missingDirectives,
    [],
    `Unregistered TDesign directives found in web src: ${missingDirectives.join('; ')}`,
  );

  const missingGlobals = [...usedGlobals.entries()]
    .filter(([prop]) => !registeredGlobals.has(prop))
    .map(([prop, files]) => `${prop} (${[...files].sort().join(', ')})`);
  assert.deepEqual(
    missingGlobals,
    [],
    `Unregistered TDesign global properties found in web src: ${missingGlobals.join('; ')}`,
  );

  const missingDirectPlugins = [...usedDirectPlugins.entries()]
    .filter(([pluginName]) => !registeredPluginSet.has(pluginName))
    .map(([pluginName, files]) => `${pluginName} (${[...files].sort().join(', ')})`);
  assert.deepEqual(
    missingDirectPlugins,
    [],
    `TDesign *Plugin imports missing app.use(...) registration in tdesign.js: ${missingDirectPlugins.join('; ')}`,
  );

  const unusedPlugins = [];
  for (const [name, caps] of pluginCapabilities.entries()) {
    const tagUsed = [...caps.tags].some((tag) => usedTags.has(tag));
    const dirUsed = [...caps.directives].some((dir) => usedDirectives.has(dir));
    const globalUsed = [...caps.globals].some((prop) => usedGlobals.has(prop));
    const directPluginUsed = usedDirectPlugins.has(name);
    if (!tagUsed && !dirUsed && !globalUsed && !directPluginUsed) {
      unusedPlugins.push(name);
    }
  }
  assert.deepEqual(
    unusedPlugins,
    [],
    `Unused TDesign plugins registered in tdesign.js (remove to keep bundle lean): ${unusedPlugins.join(', ')}`,
  );
});
