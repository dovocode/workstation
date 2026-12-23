package cua

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ComputerScript connects to one explicit local Cua sandbox via the Python
// cua-sandbox SDK without changing any global `cua do` target.
const ComputerScript = `import asyncio, json, shlex, sys
from pathlib import Path
from cua_sandbox import Sandbox

async def main():
    name, action, payload = sys.argv[1:4]
    args = json.loads(payload)
    if action == "exec":
        args.extend(sys.argv[4:])
    elif len(sys.argv) != 4:
        raise ValueError("This Cua action does not accept extra arguments")
    async with Sandbox.connect(name, local=True) as sb:
        if action == "exec":
            result = await sb.shell.run(shlex.join(args), timeout=120)
            print(result.stdout, end="")
            print(result.stderr, end="", file=sys.stderr)
            return result.returncode
        if action == "screenshot":
            data = await sb.screen.screenshot(format="png")
            with Path(args[0]).open("xb") as output:
                output.write(data)
            print(args[0])
        elif action == "click":
            await sb.mouse.click(args[0], args[1], button=args[2])
        elif action == "type":
            await sb.keyboard.type(args[0])
        elif action == "key":
            await sb.keyboard.keypress(args)
        elif action == "scroll":
            await sb.mouse.scroll(args[0], args[1], scroll_x=args[2], scroll_y=args[3])
    return 0

sys.exit(asyncio.run(main()))
`

// BuildComputerArgs constructs the argument list for `python3 -c <ComputerScript> <sandbox> <op> <jsonPayload>`.
func BuildComputerArgs(sandbox, operation string, payload any) ([]string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode cua payload: %w", err)
	}
	return []string{"-c", ComputerScript, sandbox, operation, string(raw)}, nil
}

// DefaultPython returns the configured python executable or "python3".
func DefaultPython(python string) string {
	if strings.TrimSpace(python) == "" {
		return "python3"
	}
	return python
}
