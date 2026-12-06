"""Run two real initializers against the private fixture with a 60 second bound."""
import os
import signal
import subprocess
import sys
import time

children = []
try:
    deadline = time.monotonic() + 60
    for _ in range(2):
        children.append(subprocess.Popen([sys.executable, 'charts/cozyai-workbench/files/mlflow-migrate.py'],
                                         stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                         start_new_session=True))
    for child in children:
        if child.wait(timeout=max(0.001, deadline-time.monotonic())) != 0:
            raise AssertionError('concurrent migration failed')
    print('Two concurrent migration initializers completed within 60 seconds')
finally:
    for child in children:
        if child.poll() is None:
            os.killpg(child.pid, signal.SIGKILL)
        child.wait()
