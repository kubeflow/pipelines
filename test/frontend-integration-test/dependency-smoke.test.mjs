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

// archiver-utils and WebdriverIO use the modern glob API. Keep its behavior
// covered while overriding vulnerable releases without changing Mocha's glob 8.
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
