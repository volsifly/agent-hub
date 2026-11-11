# -*- coding: utf-8 -*-
"""小满（Xiaoman）启动入口：python run.py"""
import uvicorn

from app import config

if __name__ == "__main__":
    print(f"""
╭─────────────────────────────────────────────╮
│   小满（Xiaoman）— CLI Agent 调度系统           │
│   http://{config.HOST}:{config.PORT}{" " * (28 - len(config.HOST) - len(str(config.PORT)))}│
│   调度 LLM: {"已配置 " + config.LLM_MODEL if config.llm_configured() else "未配置（用 @前缀直连）"}│
╰─────────────────────────────────────────────╯""")
    uvicorn.run("app.server:app", host=config.HOST, port=config.PORT, log_level="info")
