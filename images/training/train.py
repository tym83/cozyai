"""LLaMA-Factory DDP launcher with complete optimizer-state checkpoint recovery."""
import os
from pathlib import Path
import sys

from checkpoints import Checkpoints


def main():
    # Trainer supplies PET_* variables. torchrun propagates RANK/LOCAL_RANK.
    if "--worker" not in sys.argv:
        argv = [sys.executable, "-m", "torch.distributed.run"]
        for flag, key in (("nnodes", "PET_NNODES"), ("nproc-per-node", "PET_NPROC_PER_NODE"),
                          ("node-rank", "PET_NODE_RANK"), ("master-addr", "PET_MASTER_ADDR"),
                          ("master-port", "PET_MASTER_PORT")):
            argv += [f"--{flag}", os.environ[key]]
        argv += [__file__, "--worker"]
        os.execv(sys.executable, argv)
    import boto3
    from botocore.config import Config
    import torch.distributed as dist
    from transformers import TrainerCallback
    from llamafactory.train.tuner import run_exp
    import yaml

    local_rank = int(os.environ["LOCAL_RANK"])
    store = Checkpoints(boto3.client("s3", endpoint_url=os.environ["COZYAI_CHECKPOINT_ENDPOINT"],
                                    config=Config(retries={"max_attempts": 5, "mode": "standard"},
                                                  connect_timeout=10, read_timeout=60)),
                        os.environ["COZYAI_CHECKPOINT_BUCKET"], os.environ["COZYAI_CHECKPOINT_PREFIX"])
    root = Path("/workspace/output")
    # Each node has local storage. Only local rank zero writes it; all nodes
    # synchronize before reading, and an unavailable/corrupt store fails the job.
    import torch
    torch.cuda.set_device(local_rank)
    dist.init_process_group("nccl")
    config = yaml.safe_load(Path("/config/train.yaml").read_text())
    inputs = config.pop("cozyai_inputs")
    if local_rank == 0:
        for kind in ("model", "data"):
            source = inputs[kind]
            input_store = Checkpoints(store.client, store.bucket, source["prefix"])
            input_store.inputs(source["manifest"], source["sha256"], f"/workspace/{kind}")
        store.restore(root)
    dist.barrier()
    # Every local rank can infer the restored path after the barrier.
    candidates = list(root.glob("checkpoint-*"))
    resume = str(max(candidates, key=lambda p: int(p.name.split("-")[-1]))) if candidates else None

    class Commit(TrainerCallback):
        def on_step_end(self, args, state, control, **kwargs):
            if state.global_step >= state.max_steps:
                control.should_save = True
            return control

        def on_save(self, args, state, control, **kwargs):
            checkpoint = Path(args.output_dir) / f"checkpoint-{state.global_step}"
            # HF saves RNG state per process. Gather remote-node RNG files before
            # committing rank zero's complete model and optimizer checkpoint.
            rng_name = "rng_state.pth" if dist.get_world_size() == 1 else f"rng_state_{dist.get_rank()}.pth"
            rng = (checkpoint / rng_name).read_bytes()
            states = [None] * dist.get_world_size() if state.is_world_process_zero else None
            dist.gather_object((rng_name, rng), states, dst=0)
            if state.is_world_process_zero:
                for filename, payload in states:
                    (checkpoint / filename).write_bytes(payload)
                store.publish(checkpoint, state.global_step)
            dist.barrier()
            return control

    # Sharded optimizers need per-rank checkpoint manifests; this runtime is DDP.
    for key in ("deepspeed", "fsdp", "use_ray", "use_mca"):
        if config.get(key):
            raise ValueError(f"{key} is not supported by the DDP checkpoint runtime")
    config.update(stage="sft", do_train=True, model_name_or_path="/workspace/model", dataset_dir="/workspace/data", output_dir=str(root), finetuning_type=os.environ["COZYAI_FINETUNING_TYPE"],
                  save_strategy="steps", save_steps=int(os.environ["COZYAI_SAVE_STEPS"]),
                  save_only_model=False, save_safetensors=True, save_on_each_node=False,
                  resume_from_checkpoint=resume, overwrite_output_dir=False,
                  trust_remote_code=False, report_to="none")
    run_exp(config, callbacks=[Commit()])
    if dist.is_initialized():
        dist.destroy_process_group()


if __name__ == "__main__":
    main()
