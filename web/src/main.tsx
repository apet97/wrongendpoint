import { QueryClientProvider } from '@tanstack/react-query';
import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { App } from './App';
import { queryClient } from './api';
import { ConfirmHost, Toasts } from './components/ui';
import { initTheme } from './lib/theme';
import { RouterProvider } from './router';
import './styles.css';

initTheme();

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <RouterProvider>
        <App />
        <Toasts />
        <ConfirmHost />
      </RouterProvider>
    </QueryClientProvider>
  </StrictMode>,
);
