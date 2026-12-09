# PoC on your laptop (GTX 1050 4 GB) — count vehicles, then ask questions

What you get: the counter saves every vehicle crossing into one file (`events.db`) with a picture as proof.
Then `ask.py` answers questions like "how many trucks went out today?" from that file.
(Do the first GUIDE.md steps 1–4 first: install, camera test, `--selftest`, draw the line.)

## A. Install the question model (once)
1. Install **Ollama for Windows** (ollama.com). It starts by itself.
2. In PowerShell: `ollama pull qwen3:4b` (about 2.5 GB). If it later says "out of memory", use `ollama pull qwen3:1.7b` and add `--model qwen3:1.7b` to ask.py.
3. Use the NVIDIA GPU, not the Intel one: Windows Settings → System → Display → Graphics → add `ollama.exe` and `python.exe` (your venv) → Options → **High performance**.
4. Test: `ollama run qwen3:4b "say hi"`, then in another window `ollama ps` — it should say **100% GPU**.

4 GB is small. The detector and the question model share it. The question model unloads itself 2 minutes after each question, so counting is not slowed for long. Do not run a game or browser video at the same time.

## B. Count and save events
```
python vehicle_count.py --source "rtsp://USER:PASS@CAMERA_IP:554/stream2" ^
   --line "0.5,0.1;0.5,0.9" --camera-name gate1 --entry-direction right_to_left --db vehicle_out\events.db
```
- `--entry-direction` says which way means ENTRY at this camera (the other way is EXIT). Leave it out if you only care about left/right.
- For a recorded clip add `--start-time "2026-12-10 08:00:00"` so the times in the database are right.
- Evidence pictures go in `vehicle_out\snapshots`.

## C. Ask
```
python ask.py --db vehicle_out\events.db "how many trucks went out today?"
python ask.py --db vehicle_out\events.db            (chat mode)
```
Try: "how many vehicles yesterday", "trucks per hour today", "show the last 5 buses", "cars that went left to right this month".
Every answer ends with an **[evidence]** line: the filters it used, the time range, and the latest pictures. Read it — it shows exactly what was counted.

## What is protected, and what is not
- The model never counts. The number comes from the database, and the code checks the model's sentence against it. A wrong number is replaced by a plain sentence made by code.
- A small 4B model can still pick the **wrong filter** (for example "exit" instead of "entry"). The evidence line shows this, so check it at the start. If it happens often, tell me the question and I will tune the instructions.
- Not built yet (need your own training pictures): number plate, loaded/empty truck, helmet/PPE, fire, attendance. They will be new event types in the same database, so `ask.py` will not need redesign.

## Tested vs not tested
Tested here with a fake model and a made-up road: the database, all filters and dates, bad-input handling, the number check, and counter → database → answer.
**Not tested here:** real Ollama/Qwen3 answers, RT-DETR on a real picture, and your GPU speed. I could not download those in my sandbox. Please send me what `--selftest` and a few `ask.py` answers say.

## Sending to the Vision app instead of a local file (this repo)
```
python vehicle_count.py --source "rtsp://USER:PASS@CAMERA_IP:554/stream2" --line "0.5,0.1;0.5,0.9" ^
   --post-to http://PI_OR_APP_IP:5180 --key gvk_YOURKEY --camera-name cam1_ch1 --entry-direction right_to_left
```
The key must have `can_ingest` and the camera in its list (see the main README, "AI compute"). Ask questions in the app (Vision → AI tab).
`ask.py` / `events.py` here are the standalone laptop version and are not needed when you use the app.
