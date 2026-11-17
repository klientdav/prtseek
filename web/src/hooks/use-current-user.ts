"use client";

import { useEffect, useState } from "react";

import { auth, type CurrentUser } from "@/lib/auth";

const FALLBACK: CurrentUser = {
  id: "1",
  name: "Witch Chef",
  username: "Witch Chef",
  email: "",
  avatar: "",
  role: "operator",
};

export function useCurrentUser(): CurrentUser {
  const [user, setUser] = useState<CurrentUser>(FALLBACK);

  useEffect(() => {
    const u = auth.getCurrentUser();
    if (u) setUser(u);
  }, []);

  // 用户名是后端固定的登录名（"prtseek"），不是这个产品的名字。
  // 侧边栏底部和头像上显示的是界面文案，所以这里统一换成品牌名；
  // username 原样保留，任何需要真实登录名的调用方（改密码等）仍拿得到它。
  return { ...user, name: FALLBACK.name, username: user.username };
}
