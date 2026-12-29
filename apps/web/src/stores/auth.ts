import { queryClient } from '@/api/queryClient';
import { create } from 'zustand';
import type { User } from '@nectarpush/shared';

export type AuthStatus = 'loading' | 'authenticated' | 'must_change_password' | 'anonymous';

type AuthStore = {
  status: AuthStatus;
  user: User | null;
  setAuthenticated: (user: User) => void;
  patchUser: (user: User) => void;
  markPasswordChangeRequired: () => void;
  markAnonymous: () => void;
};

export const useAuthStore = create<AuthStore>((set, get) => ({
  status: 'loading',
  user: null,
  setAuthenticated: (user) => {
    const previous = get().user;
    if (previous && previous.id !== user.id) queryClient.clear();
    set({ status: 'authenticated', user });
  },
  patchUser: (user) => set({ user }),
  markPasswordChangeRequired: () => {
    queryClient.clear();
    set({ status: 'must_change_password' });
  },
  markAnonymous: () => {
    queryClient.clear();
    set({ status: 'anonymous', user: null });
  },
}));
