# Plugin v2 permissions

Risk tier: **Elevated**. No direct database access. `plugin.json` holds the full list; this page explains the entries that raise the tier or are not obvious.

| Entry | Why |
| --- | --- |
| `posts:read` (Elevated) | An export reads every post of the channel. No message hook is used. |
| `posts:write` (Elevated) | Sends the export to the user in a direct message. |
| `files:write` (Standard) | Uploads the export file for that message. |
