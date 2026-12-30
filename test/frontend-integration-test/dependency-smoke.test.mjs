// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Compatibility checks for the WebdriverIO dependency tree. They need neither
// Selenium nor a deployed cluster and run in a plain Node.js job in CI.
// See README.md, "Dependency compatibility checks".

import assert from "node:assert/strict";
import { mkdtemp, readFile, readdir, rm, writeFile } from "node:fs/promises";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import * as browsers from "@puppeteer/browsers";
import { ConfigParser } from "@wdio/config/node";
import { setupBrowser, setupDriver } from "@wdio/utils/node";
import { config as expectedConfig } from "./wdio.conf.js";

const configPath = fileURLToPath(new URL("./wdio.conf.js", import.meta.url));

async function loadConfig() {
  const parser = new ConfigParser(configPath);
  await parser.initialize({ mochaOpts: { retries: 1 } });
  return {
    options: parser.getConfig(),
    capabilities: parser.getCapabilities(),
    specs: parser.getSpecs(),
  };
}

test("WebdriverIO loads and merges the integration configuration", async () => {
  const { options, capabilities, specs } = await loadConfig();
  assert.equal(options.framework, expectedConfig.framework);
  assert.equal(options.hostname, expectedConfig.hostname);
  assert.equal(options.port, expectedConfig.port);
  assert.deepEqual(options.mochaOpts, {
    ...expectedConfig.mochaOpts,
    retries: 1,
  });
  assert.equal(
    capabilities[0].browserName,
    expectedConfig.capabilities[0].browserName,
  );
  assert.ok(options.specs.length > 0);
  assert.ok(specs.some((spec) => spec.endsWith("helloworld.spec.js")));
});

test("the pinned browser installer exposes the API WebdriverIO calls", () => {
  // The override must make @wdio/utils load the pinned copy, not a nested 2.x.
  const utilsRequire = createRequire(import.meta.resolve("@wdio/utils"));
  assert.equal(
    utilsRequire.resolve("@puppeteer/browsers"),
    createRequire(import.meta.url).resolve("@puppeteer/browsers"),
  );
  for (const name of [
    "install",
    "canDownload",
    "resolveBuildId",
    "detectBrowserPlatform",
    "computeExecutablePath",
  ]) {
    assert.equal(typeof browsers[name], "function", name);
  }
  assert.equal(browsers.Browser.CHROME, "chrome");
  assert.equal(browsers.ChromeReleaseChannel.STABLE, "stable");
});

test("explicit Selenium configuration skips automatic browser and driver provisioning", async () => {
  const { options, capabilities } = await loadConfig();
  const cacheDir = await mkdtemp(path.join(tmpdir(), "kfp-wdio-remote-"));
  try {
    assert.ok(options.port);
    await setupBrowser({ ...options, cacheDir }, capabilities);
    await setupDriver({ ...options, cacheDir }, capabilities);
    assert.deepEqual(await readdir(cacheDir), []);
  } finally {
    await rm(cacheDir, { recursive: true, force: true });
  }
});

test("Mocha discovers specs by wildcard and extension", () => {
  const require = createRequire(import.meta.url);
  const lookupFiles = require("mocha/lib/cli/lookup-files");
  const suite = fileURLToPath(new URL("./helloworld.spec", import.meta.url));
  assert.deepEqual(lookupFiles(suite + ".*js"), [suite + ".js"]);
  assert.deepEqual(lookupFiles(suite, ["js"]), [suite + ".js"]);
});

test("the integration lockfile excludes affected glob and minimatch versions", () => {
  const require = createRequire(import.meta.url);
  const { packages } = require("./package-lock.json");
  for (const [entry, { version }] of Object.entries(packages)) {
    if (entry.endsWith("/glob")) {
      const [major, minor, patch] = version.split(".").map(Number);
      assert.ok(
        major > 14 || (major === 14 && (minor > 0 || patch >= 6)),
        `${entry}@${version}`,
      );
    }
    if (entry.endsWith("/minimatch")) {
      const [major, minor, patch] = version.split(".").map(Number);
      assert.ok(
        major !== 11 || minor > 0 || patch >= 25,
        `${entry}@${version}`,
      );
    }
  }
});

test("archive file patterns preserve exclusions with the patched glob", async () => {
  const require = createRequire(import.meta.url);
  const { file } = require("archiver-utils");
  const cwd = await mkdtemp(path.join(tmpdir(), "kfp-archive-glob-"));
  try {
    await writeFile(path.join(cwd, "include.txt"), "included");
    await writeFile(path.join(cwd, "exclude.txt"), "excluded");
    assert.deepEqual(file.expand({ cwd }, ["*.txt", "!exclude.txt"]), [
      "include.txt",
    ]);
  } finally {
    await rm(cwd, { recursive: true, force: true });
  }
});

test("the integration lockfile uses patched css-what releases", async () => {
  const lock = JSON.parse(
    await readFile(new URL("./package-lock.json", import.meta.url), "utf8"),
  );
  const parsers = Object.entries(lock.packages).filter(([entry]) =>
    entry.endsWith("/css-what"),
  );
  assert.ok(parsers.length > 0);
  for (const [entry, { version }] of parsers) {
    assert.match(version, /^\d+\.\d+\.\d+$/);
    const [major, minor] = version.split(".").map(Number);
    assert.ok(major > 8 || (major === 8 && minor >= 1), `${entry}@${version}`);
  }
});

test("Cheerio selects shadow hosts and filters elements for WebdriverIO getHTML", async () => {
  const { load } = await import("cheerio");
  const $ = load(
    '<section data-wdio-shadow-id="abc"><span>keep</span><span hidden>omit</span></section>',
  );
  assert.equal($("[data-wdio-shadow-id]").length, 1);
  $("section > span:not(:first-child)[hidden]").remove();
  assert.equal($('[data-wdio-shadow-id="abc"]').text(), "keep");
});

test("the integration lockfile excludes vulnerable parse5 and domutils releases", async () => {
  const lock = JSON.parse(
    await readFile(new URL("./package-lock.json", import.meta.url), "utf8"),
  );
  for (const [entry, { version }] of Object.entries(lock.packages)) {
    const domutils = entry.endsWith("/domutils-v4");
    if (!domutils && !entry.endsWith("/parse5")) continue;
    assert.match(version, /^\d+\.\d+\.\d+$/);
    const [major, minor, patch] = version.split(".").map(Number);
    assert.ok(
      domutils
        ? major > 4 || (major === 4 && minor >= 1)
        : major > 8 || (major === 8 && (minor > 1 || (minor === 1 && patch >= 1))),
      `${entry}@${version}`,
    );
  }
});

test("all domutils consumers resolve the local adapter and patched implementation", async () => {
  const { packages } = JSON.parse(
    await readFile(new URL("./package-lock.json", import.meta.url), "utf8"),
  );
  const implementation = packages["node_modules/domutils-v4"];
  assert.equal(
    implementation?.name,
    "domutils",
    "expected patched domutils-v4 behind the Cheerio adapter",
  );
  for (const [entry, dependency] of Object.entries(packages)) {
    if (entry.endsWith("/domutils")) {
      assert.equal(
        dependency.resolved,
        "domutils-compat",
        `${entry}@${dependency.version} must use the Cheerio adapter`,
      );
      assert.equal(dependency.link, true, entry);
    }
  }
});

test("Cheerio streams and serializes HTML with the CommonJS parser adapter", async () => {
  const { stringStream } = createRequire(import.meta.url)("cheerio");
  const $ = await new Promise((resolve, reject) => {
    const stream = stringStream({}, (error, document) =>
      error ? reject(error) : resolve(document),
    );
    stream.write("<section>one &amp;");
    stream.end(" two</section>");
  });
  assert.equal($("section").html(), "one &amp; two");
});
