# Sessions and generated files

## Resuming a verification task

Keep `--task-id` stable. Generate a fresh `--idempotency-key` for each new request.
Reuse it only when retrying the identical request and workspace. Pass the previous
`session_id` as `--predecessor` when continuing the task. Omit it on the first run.

```bash
readyci verify --json --progress=status --intent edit-loop --task-id "$TASK_ID" --idempotency-key "$SESSION_KEY" --predecessor "$PREVIOUS_SESSION_ID"
```

When reconnecting, inspect the existing session with `readyci sessions get --json SESSION_ID`.
Use `readyci agent instructions print --target slash-commands` for host shortcuts.

## Updating fixtures

For requested fixture updates, use verification intent `fixture-update`.
Inspect the paths and preview the changes before confirming a write.

```bash
readyci agent artifacts plan --json RUN_ID --paths 'tests/fixtures/**'
readyci agent artifacts apply --json RUN_ID --paths 'tests/fixtures/**'
```

Repeat the apply command with `--confirm` only for expected, authorized changes.
Verify the updated workspace.
