'use strict';

const fs = require('fs');
const path = require('path');
const OWNED = require('./owned-install');

const AGENTS = [
  {
    name: 'caveman',
    description: 'Terse Caveman mode; keep every technical fact.',
  },
  {
    name: 'ultracave',
    description: 'Maximum-compression Caveman mode; keep technical payload intact.',
  },
  {
    name: 'megacave',
    description: 'Classical Chinese Caveman mode; technical terms stay verbatim.',
  },
];

function agentContent(repoRoot, { name, description }) {
  const skillPath = path.join(repoRoot, 'skills', name, 'SKILL.md');
  const skill = fs.readFileSync(skillPath, 'utf8');
  const frontmatter = skill.match(/^---\r?\n[\s\S]*?\r?\n---(?:\r?\n|$)/);
  if (!frontmatter) throw new Error(`missing skill frontmatter in ${skillPath}`);
  const body = skill.slice(frontmatter[0].length);
  if (!body.trim()) throw new Error(`empty skill body in ${skillPath}`);
  return `---\nname: ${name}\ndescription: ${description}\n---\n\n${body}`;
}

function install({ root, repoRoot, force = false, note = () => {} }) {
  const operations = AGENTS.map((agent) => ({
    relativePath: `agents/${agent.name}.agent.md`,
    write: (stage) => fs.writeFileSync(stage, agentContent(repoRoot, agent)),
  }));
  return OWNED.installOwned({ root, integration: 'copilot-agents', operations, force, note });
}

function uninstall({ root, dryRun = false, note = () => {}, warn = () => {} }) {
  return OWNED.uninstallOwned({ root, integration: 'copilot-agents', dryRun, note, warn });
}

module.exports = { install, uninstall, AGENT_MODES: AGENTS };
