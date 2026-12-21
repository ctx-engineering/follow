# @ctx-engineering/follow

Follow records shells in tmux, keeps their terminal output, commands and HTTP
exchanges as evidence, and runs portable QA artifacts (scenarios and
environments) against them. Linux only (x64, arm64); needs tmux 3.3 or newer.

```sh
npm install -g @ctx-engineering/follow
follow --version
follow help
```

The agent skills (`follow-artifact-create`, `-run`, `-start`, `follow-debug`,
`follow-manage`) are in the package's `skills/` folder; link them into your
agent's skills directory, for example:

```sh
ln -s "$(npm root -g)/@ctx-engineering/follow/skills/follow-artifact-run" ~/.claude/skills/
```

Documentation: https://github.com/ctx-engineering/follow#readme
