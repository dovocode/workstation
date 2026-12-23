package npmhealth

import (
	"strconv"

	"github.com/dovocode/workstation/internal/ir"
)

// HealthScript runs under the selected Node runtime so native addons like
// node-pty are checked and repaired against the exact active Node ABI.
const HealthScript = `
import { execFileSync, spawnSync } from 'node:child_process';
import { readFileSync, realpathSync } from 'node:fs';
import { createRequire } from 'node:module';
import { dirname, join } from 'node:path';
const [tool, name, executable, nativePty, repair] = process.argv.slice(1);
const directory = execFileSync('mise', ['where', tool], {encoding:'utf8'}).trim();
let manifest;
for (const modules of ['node_modules', 'lib/node_modules']) {
  try { manifest = realpathSync(join(directory, modules, name, 'package.json')); break; }
  catch(error) { if(error.code !== 'ENOENT') throw error; }
}
if (!manifest) throw new Error('Missing installed package: ' + name);
const pkg = JSON.parse(readFileSync(manifest, 'utf8'));
if (pkg.name !== name || typeof pkg.version !== 'string' || !pkg.version) throw new Error('Invalid installed package metadata');
const require = createRequire(manifest);
const execute = (command,args) => {
  const result = spawnSync(command,args,{stdio:'inherit',timeout:300000});
  if(result.error) throw result.error;
  if(result.status !== 0) process.exit(result.status ?? 1);
};
if (nativePty === 'true') {
  if (repair === 'true') {
    const dependency = dirname(require.resolve('node-pty/package.json'));
    for (const script of ['install','postinstall']) execute('npm',['--prefix',dependency,'--ignore-scripts','run',script,...(script === 'postinstall' ? ['--if-present'] : [])]);
  }
  const pty = require('node-pty');
  const terminal = pty.spawn('/bin/sh',['-c','exit 0'],{env:process.env});
  const timeout = setTimeout(() => { terminal.kill(); process.exit(1); },5000);
  terminal.onExit(({exitCode}) => {clearTimeout(timeout); process.exitCode = exitCode;});
} else {
  if (repair === 'true') {
    // npm reinstalls the exact observed package version into the same mise prefix.
    execute('npm',['install','--global','--force','--include=optional','--prefix',directory,name+'@'+pkg.version]);
  }
  if (!executable || executable.includes('/')) throw new Error('Expected a package executable name');
  execute(join(directory,'bin',executable),['--version']);
}
`

// Options configures an npm_health check/repair command.
type Options struct {
	Tool        string
	Package     string
	Executable  string
	NativePTY   bool
	Home        string
	Environment map[string]string
}

// BuildCommand returns the mise + node invocation for checking or repairing an installed npm package.
func BuildCommand(opts Options, repair bool) ir.CommandSpec {
	return ir.CommandSpec{
		Command: "mise",
		Args: []string{
			"--cd", opts.Home,
			"exec", "--",
			"node", "--input-type=module", "-e", HealthScript,
			opts.Tool, opts.Package, opts.Executable,
			strconv.FormatBool(opts.NativePTY),
			strconv.FormatBool(repair),
		},
		Cwd:         opts.Home,
		Environment: opts.Environment,
	}
}
