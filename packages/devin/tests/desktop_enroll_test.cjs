"use strict";

const assert = require("node:assert/strict");
const fs = require("node:fs");
const Module = require("node:module");
const os = require("node:os");
const path = require("node:path");
const { test } = require("node:test");

const authCommand = "devin.provideWindsurfAuthTokenToAuthProvider";
const openCommand = "workbench.action.switchToWindsurfAgentWindowMode";
const origin = "http://127.0.0.1:50001";
const code = "ott$" + "c0ffee00".repeat(8);

test("the managed profile opens the Agent window only after local registration", async t => {
    for (const [name, account, endpoint, expected] of [
        ["local", "Magpie Local", origin, [authCommand, openCommand]],
        ["foreign account", "Other", origin, [authCommand]],
        ["foreign endpoint", "Magpie Local", "https://example.invalid", []],
    ]) {
        await t.test(name, async t => {
            const dir = fs.mkdtempSync(path.join(os.tmpdir(), "devin-enroll-"));
            t.after(() => fs.rmSync(dir, { recursive: true }));
            const script = path.join(dir, "desktop_enroll.js");
            fs.copyFileSync(path.join(__dirname, "../scripts/desktop_enroll.js"), script);
            const request = path.join(dir, "request.json");
            fs.writeFileSync(request, JSON.stringify({ code, port: 50001, numericOrigin: origin }), { mode: 0o600 });
            const calls = [];
            const vscode = {
                env: {},
                workspace: { getConfiguration: () => ({ get: () => endpoint }) },
                commands: {
                    executeCommand: async (command, ...args) => {
                        calls.push(command);
                        if (command === authCommand) {
                            assert.deepEqual(args, [code]);
                            assert.equal(fs.existsSync(request), false);
                            return { session: { account: { label: account } } };
                        }
                        assert.deepEqual(args, []);
                    },
                },
            };
            const originalLoad = Module._load;
            let extension;
            try {
                Module._load = function (name, ...args) {
                    return name === "vscode" ? vscode : originalLoad.call(this, name, ...args);
                };
                extension = require(script);
            } finally {
                Module._load = originalLoad;
            }
            await extension.activate();
            await extension.activate();
            assert.deepEqual(calls, expected);
            assert.equal(fs.existsSync(request), false);
            assert.equal(fs.existsSync(path.join(dir, "enrolled")), name === "local");
            assert.equal(fs.existsSync(path.join(dir, "refused")), name !== "local");
        });
    }
});
