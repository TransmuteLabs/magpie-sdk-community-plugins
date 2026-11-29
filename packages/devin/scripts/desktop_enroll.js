"use strict";

const fs = require("node:fs");
const net = require("node:net");
const path = require("node:path");
const vscode = require("vscode");

const requestPath = path.join(__dirname, "request.json");

function takeRequest() {
    let fd;
    try {
        fd = fs.openSync(requestPath, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW | fs.constants.O_NONBLOCK);
        const info = fs.fstatSync(fd);
        if (!info.isFile() || info.uid !== process.getuid() || (info.mode & 0o777) !== 0o600 ||
                info.size < 1 || info.size > 512) {
            throw new Error("invalid local request");
        }
        const data = Buffer.alloc(513);
        const size = fs.readSync(fd, data);
        fs.unlinkSync(requestPath);
        if (size !== info.size) {
            throw new Error("truncated local request");
        }
        return JSON.parse(data.subarray(0, size).toString("utf8"));
    } catch (error) {
        if (error.code !== "ENOENT") {
            throw error;
        }
        return undefined;
    } finally {
        if (fd !== undefined) {
            fs.closeSync(fd);
        }
    }
}

function mark(result) {
    fs.writeFileSync(path.join(__dirname, result), "", { flag: "wx", mode: 0o600 });
}

exports.activate = async function () {
    try {
        if (vscode.env.remoteName) {
            return;
        }
        const request = takeRequest();
        if (request === undefined) {
            return;
        }
        const { code, port, numericOrigin } = request;
        const endpoint = vscode.workspace.getConfiguration("codeium").get("apiServerUrl");
        const numeric = new URL(numericOrigin);
        const loopback = (net.isIPv4(numeric.hostname) && numeric.hostname.startsWith("127.")) ||
            numeric.hostname === "[::1]";
        if (!Number.isInteger(port) || port < 1 || port > 65535 || !loopback ||
                numericOrigin !== `http://${numeric.hostname}:${port}` ||
                ![numericOrigin, `http://localhost:${port}`].includes(endpoint) ||
                typeof code !== "string" || code.length !== 68 || !/^ott\$[0-9a-f]{64}$/i.test(code)) {
            mark("refused");
            return;
        }
        const result = await vscode.commands.executeCommand("devin.provideWindsurfAuthTokenToAuthProvider", code);
        if (result?.session?.account?.label !== "Magpie Local" || result.error) {
            mark("refused");
            return;
        }
        await vscode.commands.executeCommand("workbench.action.switchToWindsurfAgentWindowMode");
        mark("enrolled");
    } catch {
        mark("refused");
    }
};
