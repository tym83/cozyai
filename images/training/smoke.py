"""CPU-only K12 stand probe. Uses the real S3 commit/restore path, no ML imports."""
import json
import os
from pathlib import Path
import time
import boto3
from checkpoints import Checkpoints

store = Checkpoints(boto3.client("s3", endpoint_url=os.environ["COZYAI_CHECKPOINT_ENDPOINT"]),
                    os.environ["COZYAI_CHECKPOINT_BUCKET"], os.environ["COZYAI_CHECKPOINT_PREFIX"])
root = Path("/workspace/smoke")
restored = store.restore(root)
step = int(Path(restored).name.split("-")[-1]) if restored else 0
print(json.dumps({"event": "restored", "step": step}), flush=True)
# Only one node writes the shared checkpoint, matching rank-zero DDP semantics.
rank = int(os.environ.get("PET_NODE_RANK", "0"))
while True:
    time.sleep(2)
    step += 1
    if rank == 0:
        checkpoint = root / f"checkpoint-{step}"
        checkpoint.mkdir(parents=True, exist_ok=True)
        (checkpoint / "trainer_state.json").write_text(json.dumps({"global_step": step}))
        store.publish(checkpoint, step)
        print(json.dumps({"event": "committed", "step": step}), flush=True)
