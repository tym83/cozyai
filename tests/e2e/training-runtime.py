"""Exercise the shipped training stack without downloads, GPUs or a writable root."""
import getpass
import importlib.util
import json
import os
from pathlib import Path
import tempfile

import torch
from tokenizers import Tokenizer
from tokenizers.models import WordLevel
from tokenizers.pre_tokenizers import Whitespace
from transformers import LlamaConfig, LlamaForCausalLM, PreTrainedTokenizerFast
from llamafactory.train.tuner import run_exp

assert os.getuid() != 0
assert Path.cwd() == Path("/opt/cozyai")
assert os.access(Path.cwd(), os.R_OK | os.X_OK)
assert getpass.getuser() == "cozyai"
assert not Path('/bin/sh').exists()
assert importlib.util.find_spec('pip') is None
assert importlib.util.find_spec('gradio') is None
assert torch.distributed.is_nccl_available(), 'CUDA/NCCL libraries absent'
# This only checks the compiled backend. GPU execution and IB require the probe.
torch.set_num_threads(2)
with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    model_path = root / 'model'
    vocab = {'<unk>': 0, '<s>': 1, '</s>': 2, '<pad>': 3, 'bank': 4, 'test': 5}
    tokenizer = Tokenizer(WordLevel(vocab, unk_token='<unk>'))
    tokenizer.pre_tokenizer = Whitespace()
    fast = PreTrainedTokenizerFast(tokenizer_object=tokenizer, unk_token='<unk>', bos_token='<s>', eos_token='</s>', pad_token='<pad>')
    fast.save_pretrained(model_path)
    model = LlamaForCausalLM(LlamaConfig(vocab_size=len(vocab), hidden_size=16, intermediate_size=32, num_hidden_layers=1, num_attention_heads=2, num_key_value_heads=2, bos_token_id=1, eos_token_id=2, pad_token_id=3))
    model.save_pretrained(model_path, safe_serialization=True)
    (root / 'tiny.json').write_text(json.dumps([{'text': 'bank test ' * 16}] * 4))
    (root / 'dataset_info.json').write_text(json.dumps({'tiny': {'file_name': 'tiny.json', 'columns': {'prompt': 'text'}}}))
    output = root / 'output'
    args = dict(model_name_or_path=str(model_path), stage='pt', finetuning_type='lora', lora_target='q_proj,v_proj', lora_rank=2,
                dataset='tiny', dataset_dir=str(root), output_dir=str(output), do_train=True,
                use_cpu=True, bf16=False, fp16=False, flash_attn='disabled', cutoff_len=16,
                max_steps=2, per_device_train_batch_size=1, gradient_accumulation_steps=1,
                save_steps=1, logging_steps=1, report_to='none', overwrite_output_dir=True,
                preprocessing_num_workers=1, dataloader_num_workers=0, disable_tqdm=True)
    run_exp(args)
    checkpoint = output / 'checkpoint-2'
    assert (checkpoint / 'optimizer.pt').is_file(), 'optimizer state missing'
    assert (checkpoint / 'scheduler.pt').is_file(), 'scheduler state missing'
    assert json.loads((checkpoint / 'trainer_state.json').read_text())['global_step'] == 2
    args.update(max_steps=3, resume_from_checkpoint=str(checkpoint), overwrite_output_dir=False)
    run_exp(args)
    assert json.loads((output / 'checkpoint-3' / 'trainer_state.json').read_text())['global_step'] == 3
print(json.dumps({'status': 'passed', 'trainedSteps': 2, 'resumedStep': 3, 'hardwareQualified': False}))
