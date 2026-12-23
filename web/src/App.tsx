import React from 'react';
import { Navigate, Route, Routes } from 'react-router-dom';
import { Layout } from '@/components/Layout';
import { useAuth, roleHomePath } from '@/lib/auth';
import { AuthPage } from '@/pages/AuthPage';
import { CustomerPage } from '@/pages/CustomerPage';
import { RestaurantPage } from '@/pages/RestaurantPage';
import { RiderPage } from '@/pages/RiderPage';
import { AdminOpsPage } from '@/pages/AdminOpsPage';

export const App: React.FC = () => {
  const { session } = useAuth();

  return (
    <Layout>
      <Routes>
        <Route path="/" element={<Navigate to={roleHomePath(session?.role)} replace />} />
        <Route path="/auth" element={<AuthPage />} />
        <Route path="/customer" element={<CustomerPage />} />
        <Route path="/restaurant" element={<RestaurantPage />} />
        <Route path="/rider" element={<RiderPage />} />
        <Route path="/admin" element={<AdminOpsPage />} />
        <Route path="*" element={<Navigate to="/" replace />} />
      </Routes>
    </Layout>
  );
};

export default App;
