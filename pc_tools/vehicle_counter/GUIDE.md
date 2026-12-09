# Gavety Vision PoC on your laptop (GTX 1050)

What you get: the camera is watched by an AI, every vehicle that crosses your line is saved in a small database
(with a picture), and you can ask questions in plain English:  **"how many trucks went left to right today?"**

```
camera/video ─► detector (RT-DETR) ─► tracker ─► line counter ─► events.db  ◄── ask.py ◄── your question
                  runs on the GPU                              (+ pictures)     small language model (Ollama)
```
The language model never counts. It only turns your sentence into a small query. The number comes from the database,
and the answer shows the time range and first/last crossing. If there is no data for the time you ask, it says so (not "0").

## Which models fit a GTX 1050 (2 or 4 GB memory)
| Job | Model | Size | Where it runs |
|---|---|---|---|
| Find vehicles | RT-DETR r18 (Apache-2.0) | ~80 MB | GPU |
| Understand questions | **qwen3:4b** (Apache-2.0) — or **qwen3:1.7b** if the laptop is slow | 2.5 GB / 1.4 GB | CPU or GPU |
The big models (27B etc.) will NOT run on this laptop; they are for the real factory server. For this PoC the small ones are enough because the language model only has to parse short questions.

## Part A — one-time setup (Windows, PowerShell)
1. Python venv + PyTorch (old card, so the CUDA 12.6 build):
```
py -3.12 -m venv vc
vc\Scripts\activate
pip install "torch==2.14.*" torchvision --index-url https://download.pytorch.org/whl/cu126
pip install -r requirements.txt
```
2. Ollama (runs the small language model): install from ollama.com, then
```
ollama pull qwen3:4b
```
(If your laptop has only 8 GB RAM or feels slow: `ollama pull qwen3:1.7b` and add `--model qwen3:1.7b` below.)

## Part B — record events
Draw the line once, then run (video file first, camera later):
```
python vehicle_count.py --source road.mp4 --pick-line
python vehicle_count.py --source road.mp4 --line "0.5,0.1;0.5,0.9" --db events.db --name front-road --start-time "2026-12-10 08:00:00"
```
Live from the camera (the clock is real, `--start-time` is not needed):
```
python vehicle_count.py --source "rtsp://USER:PASS@CAMERA_IP:554/stream2" --line "0.5,0.1;0.5,0.9" --db events.db --name front-road
```
Each crossing = one row in `events.db` + a picture in `vehicle_out\snapshots\`.

## Part C — ask questions
```
python ask.py "how many trucks went left to right today?"
python ask.py "how many of each type yesterday?"
python ask.py "cars between 8 and 10 in the morning"
python ask.py "vehicles per hour today"
python ask.py "show the latest buses"
python ask.py                        (chat mode)
```
Useful options: `--show` (see how the question was understood), `--llm-cpu` (keep the language model off the GPU while the counter runs),
`--no-llm` (built-in word matcher only), `--model qwen3:1.7b`.
If Ollama is not running, ask.py still answers common questions with the word matcher.

## Honest status
- Tested here: the counting logic, the database, all question types, wrong/garbage model output handling, and the whole chain using a fake Ollama.
- NOT tested here (this sandbox blocks model downloads): the real RT-DETR on real pictures, and the real qwen3 model. Check on your laptop: run `--selftest` for speed, then compare the counts with your own count of a 5-minute clip, and try 20 real questions.
- This PoC has no plate reading, no loaded/empty, no helmet yet. Those are new event types on the same database.

## Files
`vehicle_count.py` counter · `events.py` database · `ask.py` questions · `test_vehicle_count.py`, `test_ask.py` tests (no model needed) · `requirements.txt`
