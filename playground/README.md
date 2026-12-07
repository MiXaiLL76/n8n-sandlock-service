# Sandbox Playground

A browser UI for the API of the sandbox service. Use it to try sandboxes by hand.

## Features

- Create, list, select and delete sandboxes
- Run commands in the selected sandbox and see the output as it arrives
- Command history (arrow keys)
- Stop a running command with Ctrl+C
- Browse, view, edit and create files in a sandbox

## Usage

```sh
npm install
npm start          # or: make playground from the repo root
```

Then open `http://localhost:5173` in your browser. The service must run with `SANDBOX_API_ENABLE_CORS=true`. With Docker Compose, put that line into the file `.env`.

Enter the **Base URL** of the service (default: `http://localhost:8080`) and your **API Key** in the sidebar. Then create or select a sandbox.

## Settings

The browser keeps the base URL and the API key in `localStorage`.
