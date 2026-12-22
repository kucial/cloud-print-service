// The agent prompts for the one-time token, keeping it out of shell history.
export function agentSetupCommands(server: string) {
  return {
    win_svc: `.\\cps-agent.exe -setup -install -server "${server}"`,
    linux: `cps-agent -setup -server "${server}" -config ./agent.json`,
  };
}
